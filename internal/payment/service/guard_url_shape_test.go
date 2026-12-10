package service

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestURLGuardAcceptsBareHostAndIP pins the field complaint: a merchant filled
// 189.105.117.47 (or 189.105.117.47/notify) into 通知地址 and got told it pointed
// at an internal address. Those inputs are not URLs at all, so the fix fills in
// https and lets the normal SSRF rules run on the result.
func TestURLGuardAcceptsBareHostAndIP(t *testing.T) {
	guard := URLGuard{}
	for _, target := range []string{
		"https://189.105.117.47",
		"https://189.105.117.47/notify",
		"https://189.105.117.47:8443/cb?x=1",
		" http://189.105.117.47/cb ",
		"189.105.117.47",
		"189.105.117.47/notify",
		"189.105.117.47:8443/cb",
		"//189.105.117.47/cb",
		"merchant.example.com/notify",
	} {
		if err := guard.Check(context.Background(), CreateCommand{
			MerchantID: "merchant-1", OutTradeNo: "SHAPE", PaymentType: "alipay", Name: "t",
			Amount: 100, NotifyURL: target,
		}); err != nil {
			t.Fatalf("%q 应放行，得到 %v", target, err)
		}
	}
}

// TestURLGuardExplainsWhatIsWrong pins the merchant-facing messages. Reporting
// every refusal as "internal address" is what made the field report confusing:
// the merchant's address was public, just not a URL.
func TestURLGuardExplainsWhatIsWrong(t *testing.T) {
	guard := URLGuard{}
	cases := map[string]string{
		// 真的是内网：保留原文案
		"http://127.0.0.1:8080/notify":      URLGuardReason,
		"http://10.0.0.7/notify":            URLGuardReason,
		"http://localhost/notify":           URLGuardReason,
		"http://169.254.169.254/meta-data/": URLGuardReason,
		// 形状不对：各自给人话
		"ftp://merchant.example/notify":      urlReasonSchemeType,
		"javascript:alert(1)":                urlReasonSchemeType,
		"http://user:pass@merchant.example/": urlReasonCredentials,
	}
	for target, wantReason := range cases {
		err := guard.Check(context.Background(), CreateCommand{
			MerchantID: "merchant-1", OutTradeNo: "BAD", PaymentType: "alipay", Name: "t",
			Amount: 100, NotifyURL: target,
		})
		var refused Rejection
		if !errors.As(err, &refused) {
			t.Fatalf("%q 应被拒，得到 %v", target, err)
		}
		if !strings.HasPrefix(refused.Reason, wantReason) {
			t.Fatalf("%q 的提示 = %q，应以 %q 开头", target, refused.Reason, wantReason)
		}
	}
}

// TestCreateNormalizesBareHostCallback stores a complete URL: a value without a
// scheme cannot be called back at all, so filling it in at creation time is what
// keeps a "working" order from silently never notifying.
func TestCreateNormalizesBareHostCallback(t *testing.T) {
	db := testDatabase(t, "service-callback-normalize")
	service := New(db, nil).WithGuards(URLGuard{})
	order, created, err := service.Create(context.Background(), CreateCommand{
		MerchantID: "merchant-1", OutTradeNo: "NORM-1", PaymentType: "alipay", Name: "test",
		Amount: 100, NotifyURL: "189.105.117.47/notify", ReturnURL: "//merchant.example/back",
	})
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if order.NotifyURL != "https://189.105.117.47/notify" {
		t.Fatalf("notify_url = %q", order.NotifyURL)
	}
	if order.ReturnURL == nil || *order.ReturnURL != "https://merchant.example/back" {
		t.Fatalf("return_url = %v", order.ReturnURL)
	}
}
