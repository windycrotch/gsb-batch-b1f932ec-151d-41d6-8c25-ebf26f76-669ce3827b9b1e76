package callback

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	channelconfig "gorixpay/internal/channel/config"
	channelrouter "gorixpay/internal/channel/router"
	"gorixpay/internal/compat/epay/signing"
	"gorixpay/internal/outbox"
	paymentmodel "gorixpay/internal/payment/model"
	"gorixpay/internal/platform/secret"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func TestEpayHandlerVerifiesAndCompletesPayment(t *testing.T) {
	db, order := callbackDatabase(t, "callback-http-success")
	configs := callbackChannel(t, db)
	router := gin.New()
	RegisterEpay(router, db, configs, New(db, time.Now))
	values := callbackValues(order.TradeNo, order.Amount, "UPSTREAM-1", "secret")
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/payment/callback/epay/channel-1", strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != "success" {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
	var updated paymentmodel.Order
	if err := db.First(&updated, "id = ?", order.ID).Error; err != nil || updated.Status != paymentmodel.StatusPaid {
		t.Fatalf("order=%+v err=%v", updated, err)
	}
	var count int64
	if err := db.Model(&outbox.Message{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("outbox count=%d err=%v", count, err)
	}
}

func TestEpayHandlerRejectsTamperedCallback(t *testing.T) {
	db, order := callbackDatabase(t, "callback-http-tampered")
	configs := callbackChannel(t, db)
	router := gin.New()
	RegisterEpay(router, db, configs, New(db, time.Now))
	values := callbackValues(order.TradeNo, order.Amount, "UPSTREAM-1", "secret")
	values.Set("money", "9.99")
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/payment/callback/epay/channel-1", strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	router.ServeHTTP(response, request)
	if strings.TrimSpace(response.Body.String()) == "success" {
		t.Fatal("tampered callback accepted")
	}
	var updated paymentmodel.Order
	if err := db.First(&updated, "id = ?", order.ID).Error; err != nil || updated.Status != paymentmodel.StatusPending {
		t.Fatalf("order=%+v err=%v", updated, err)
	}
}

// TestEpayHandlerRejectsSmuggledCallbackParams pins the public Epay signature
// bypass (new-api #4279 / sub2api #7875): the canonical string is `k=v&k=v` with
// unescaped values, so an attacker who can obtain one valid signature can splice
// extra top-level parameters into the callback and have them verify. A real
// notification only carries the fixed field set, so anything extra is refused
// before the signature is even looked at.
func TestEpayHandlerRejectsSmuggledCallbackParams(t *testing.T) {
	db, order := callbackDatabase(t, "callback-http-smuggled")
	configs := callbackChannel(t, db)
	router := gin.New()
	RegisterEpay(router, db, configs, New(db, time.Now))

	base := callbackValues(order.TradeNo, order.Amount, "UPSTREAM-1", "secret")
	// 攻击者额外塞进来的字段：真实的 Epay 通知不会带 return_url / notify_url / device。
	for _, smuggled := range []string{"return_url", "notify_url", "device", "attach"} {
		values := url.Values{}
		for name, entry := range base {
			values[name] = entry
		}
		values.Set(smuggled, "https://evil.example/x?trade_status=TRADE_SUCCESS")
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost,
			"/api/v1/payment/callback/epay/channel-1", strings.NewReader(values.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		router.ServeHTTP(response, request)
		if strings.TrimSpace(response.Body.String()) == "success" {
			t.Fatalf("smuggled param %q accepted", smuggled)
		}
	}

	var updated paymentmodel.Order
	if err := db.First(&updated, "id = ?", order.ID).Error; err != nil || updated.Status != paymentmodel.StatusPending {
		t.Fatalf("order=%+v err=%v", updated, err)
	}
}

// TestEpayHandlerWhitelistCanBeRelaxedPerChannel documents the escape hatch: a
// cloned Epay platform that adds its own fields would otherwise have every real
// notification refused, so the channel can opt out — at the cost of a warning in
// the log every time an unexpected field shows up.
func TestEpayHandlerWhitelistCanBeRelaxedPerChannel(t *testing.T) {
	db, order := callbackDatabase(t, "callback-http-relaxed")
	configs := callbackChannelWithExtra(t, db, map[string]string{"allow_extra_notify_params": "true"})
	router := gin.New()
	RegisterEpay(router, db, configs, New(db, time.Now))

	values := callbackValuesWithField(t, order.TradeNo, order.Amount, "UPSTREAM-2", "secret",
		"api_trade_no", "CLONE-ONLY-FIELD")
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost,
		"/api/v1/payment/callback/epay/channel-1", strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	router.ServeHTTP(response, request)

	if strings.TrimSpace(response.Body.String()) != "success" {
		t.Fatalf("放宽白名单后，带额外字段的真实回调应通过：status=%d body=%q",
			response.Code, response.Body.String())
	}
}

// callbackValuesWithField builds a notification that carries one extra field and
// signs it — exactly what a cloned Epay platform does when it adds its own field.
func callbackValuesWithField(t *testing.T, tradeNo string, amount int64, upstreamTradeNo, key, field, value string) url.Values {
	t.Helper()
	params := map[string]any{
		"pid": "1001", "trade_no": upstreamTradeNo, "out_trade_no": tradeNo,
		"type": "alipay", "name": "test", "money": formatCallbackAmount(amount),
		"trade_status": "TRADE_SUCCESS", "sign_type": "MD5", field: value,
	}
	params["sign"] = signing.SignMD5(params, key)
	values := make(url.Values, len(params))
	for name, entry := range params {
		values.Set(name, entry.(string))
	}
	return values
}

func callbackChannel(t *testing.T, db *gorm.DB) *channelconfig.Service {
	return callbackChannelWithExtra(t, db, nil)
}

func callbackChannelWithExtra(t *testing.T, db *gorm.DB, extra map[string]string) *channelconfig.Service {
	t.Helper()
	if err := db.AutoMigrate(&channelrouter.Channel{}); err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.NewCipher([]byte("01234567890123456789012345678901"), "v1")
	if err != nil {
		t.Fatal(err)
	}
	configs := channelconfig.NewService(cipher)
	encrypted, err := configs.Encrypt("channel-1", channelconfig.Config{
		APIURL: "https://upstream.example", PID: "1001", Key: "secret", Extra: extra,
	})
	if err != nil {
		t.Fatal(err)
	}
	channel := channelrouter.Channel{ID: "channel-1", Name: "epay", PluginCode: "epay", PaymentType: "alipay", Priority: 1, Weight: 100, Status: channelrouter.StatusActive, ConfigEncrypted: encrypted}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatal(err)
	}
	return configs
}

func callbackValues(tradeNo string, amount int64, upstreamTradeNo, key string) url.Values {
	params := map[string]any{
		"pid": "1001", "trade_no": upstreamTradeNo, "out_trade_no": tradeNo,
		"type": "alipay", "name": "test", "money": formatCallbackAmount(amount),
		"trade_status": "TRADE_SUCCESS", "sign_type": "MD5",
	}
	params["sign"] = signing.SignMD5(params, key)
	values := make(url.Values, len(params))
	for name, value := range params {
		values.Set(name, value.(string))
	}
	return values
}
