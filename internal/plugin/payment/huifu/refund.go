package huifu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	pluginpayment "gorixpay/internal/plugin/payment"
)

// Refund returns money for a paid order. Huifu exposes two different refund
// endpoints and the right one depends on how the payment was taken, exactly like
// upstream's huifu_plugin.php: refund() for the direct product, refund_combine()
// for 托管, and Plugin::refund() picks between them by $order['combine'].
func (plugin *Plugin) Refund(ctx context.Context, request pluginpayment.RefundRequest) (pluginpayment.RefundResult, error) {
	client, err := newClient(request.Configuration, plugin.client)
	if err != nil {
		return pluginpayment.RefundResult{}, err
	}
	if strings.TrimSpace(request.RefundNo) == "" || request.Amount <= 0 {
		return pluginpayment.RefundResult{}, fmt.Errorf("%w: refund number and amount", pluginpayment.ErrInvalidConfiguration)
	}
	huifuID := pluginpayment.ConfigValue(request.Configuration, "huifu_id", client.sysID)

	// req_date and req_seq_id identify this refund request. Upstream sends
	// req_date = date("Ymd") and req_seq_id = $order['refund_no'] — the request
	// date is the day the refund is issued, never a prefix of the refund number.
	data := map[string]json.RawMessage{
		"req_date":   rawValue(plugin.reqDate()),
		"req_seq_id": rawValue(request.RefundNo),
		"huifu_id":   rawValue(huifuID),
		"ord_amt":    rawValue(pluginpayment.FormatAmount(request.Amount)),
	}

	// The original transaction the refund points at. Upstream always uses our own
	// trade number here (org_req_seq_id => $order['trade_no']) plus its first eight
	// digits as org_req_date, because req_seq_id at payment time was exactly that
	// trade number with req_date being its date part.
	orgTradeNo := strings.TrimSpace(request.TradeNo)
	if orgTradeNo == "" {
		return pluginpayment.RefundResult{}, fmt.Errorf("%w: original trade number", pluginpayment.ErrInvalidConfiguration)
	}
	data["org_req_seq_id"] = rawValue(orgTradeNo)
	data["org_req_date"] = rawValue(orgDate(orgTradeNo, plugin.now()))

	var path string
	if hostingMode(request.Configuration) {
		path = hostingRefundPath
	} else {
		path = directRefundPath
	}

	response, err := client.post(ctx, path, data)
	if err != nil {
		return pluginpayment.RefundResult{}, err
	}
	if err := businessError(response); err != nil {
		return pluginpayment.RefundResult{}, err
	}
	result := pluginpayment.RefundResult{Amount: request.Amount}
	if value := strings.TrimSpace(rawString(response, "hf_seq_id")); value != "" {
		result.ChannelRefundNo = value
	}
	return result, nil
}

// reqDate is the request date tag Huifu wants, date("Ymd") upstream.
func (plugin *Plugin) reqDate() string {
	return plugin.now().Format("20060102")
}

// orgDate is the original transaction date: the first eight digits of the trade
// number, which is a timestamp prefix we generated ourselves (20060102150405 +
// random). Falling back to now covers hand-entered trade numbers.
func orgDate(tradeNo string, now time.Time) string {
	if len(tradeNo) >= 8 && isDigits(tradeNo[:8]) {
		return tradeNo[:8]
	}
	return now.Format("20060102")
}

func isDigits(value string) bool {
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}
