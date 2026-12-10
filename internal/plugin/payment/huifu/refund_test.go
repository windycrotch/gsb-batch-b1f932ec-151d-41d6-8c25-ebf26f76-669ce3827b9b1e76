package huifu

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	pluginpayment "gorixpay/internal/plugin/payment"
)

// fixedNow pins the clock so req_date does not follow the wall calendar. Without
// it the assertion below starts failing the day after it was written — which is
// exactly what happened in CI on 2026-12-09.
var fixedNow = func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) }

// TestRefundUsesHostingEndpointForHostedChannels pins the two refund routes: a
// 托管 channel must refund through htRefund (upstream huifu_plugin.php
// refund_combine), while the direct product uses the scanpay refund. Sending a
// 托管 payment to the scanpay endpoint answers "订单不存在", which looks like a
// refund bug but is really a routing mistake.
func TestRefundUsesHostingEndpointForHostedChannels(t *testing.T) {
	merchant, platform := newKeyMaterial(t), newKeyMaterial(t)
	gateway, recorded := newGateway(t, &merchant.private.PublicKey, platform.private, func(map[string]json.RawMessage) map[string]any {
		return map[string]any{"resp_code": "00000000", "resp_desc": "成功", "hf_seq_id": "HF20261121001", "ord_amt": "0.01"}
	})
	defer gateway.Close()

	plugin := New(gateway.Client())
	plugin.now = fixedNow
	result, err := plugin.Refund(context.Background(), pluginpayment.RefundRequest{
		TradeNo: "202611152200000001", RefundNo: "AR20261121123456", Amount: 1, Currency: "CNY",
		Description: "管理员退款",
		Configuration: createConfig(merchant, platform, gateway.URL, map[string]string{
			"project_id": "PROJECTID2026051265060546",
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ChannelRefundNo != "HF20261121001" {
		t.Fatalf("channel refund no=%q", result.ChannelRefundNo)
	}
	for key, want := range map[string]string{
		"req_seq_id": "AR20261121123456",
		// 上游 refund_combine: 'req_date' => date("Ymd")，是发起退款的当天，
		// 不是退款号的日期前缀。退款号是我们自己生成的 AR+时间戳，前缀是 "AR"，
		// 截八位会拼出 "AR202611" 这种非法日期。
		"req_date":       "20261208",
		"ord_amt":        "0.01",
		"org_req_seq_id": "202611152200000001",
		"org_req_date":   "20261115",
		"huifu_id":       "6666000197954883",
	} {
		if got := fieldString(t, recorded.data, key); got != want {
			t.Errorf("%s=%q want %q", key, got, want)
		}
	}
}

// TestRefundUsesDirectEndpointForNativeChannels pins the other route: a direct
// (native) channel refunds through /v3/trade/payment/scanpay/refund, the same
// endpoint upstream huifu_plugin.php::refund() calls. The two routes take the
// identical parameter set upstream (refund() and refund_combine() differ only in
// the path and the function name), so a wrong route is indistinguishable from a
// wrong payload until the gateway answers 订单不存在.
func TestRefundUsesDirectEndpointForNativeChannels(t *testing.T) {
	merchant, platform := newKeyMaterial(t), newKeyMaterial(t)
	gateway, recorded := newGateway(t, &merchant.private.PublicKey, platform.private, func(map[string]json.RawMessage) map[string]any {
		return map[string]any{"resp_code": "00000000", "resp_desc": "成功", "hf_seq_id": "HF20261121002", "ord_amt": "0.01"}
	})
	defer gateway.Close()

	plugin := New(gateway.Client())
	plugin.now = fixedNow
	result, err := plugin.Refund(context.Background(), pluginpayment.RefundRequest{
		TradeNo: "202611152200000002", RefundNo: "AR20261121123457", Amount: 1, Currency: "CNY",
		Configuration: createConfig(merchant, platform, gateway.URL, map[string]string{"mode": "native"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ChannelRefundNo != "HF20261121002" {
		t.Fatalf("channel refund no=%q", result.ChannelRefundNo)
	}
	if got := fieldString(t, recorded.data, "req_seq_id"); got != "AR20261121123457" {
		t.Errorf("req_seq_id=%q", got)
	}
	// org_req_date 是原交易号的前八位（我们自己生成的 20060102150405 前缀）。
	if got := fieldString(t, recorded.data, "org_req_date"); got != "20261115" {
		t.Errorf("org_req_date=%q want %q", got, "20261115")
	}
}

// TestRefundRejectsMissingTradeNumber keeps the refusal local: without the
// original trade number there is nothing to point the refund at, and the gateway
// would answer with an unhelpful 订单不存在.
func TestRefundRejectsMissingTradeNumber(t *testing.T) {
	merchant, platform := newKeyMaterial(t), newKeyMaterial(t)
	gateway, _ := newGateway(t, &merchant.private.PublicKey, platform.private, func(map[string]json.RawMessage) map[string]any {
		return map[string]any{"resp_code": "00000000", "resp_desc": "成功"}
	})
	defer gateway.Close()

	plugin := New(gateway.Client())
	plugin.now = fixedNow
	_, err := plugin.Refund(context.Background(), pluginpayment.RefundRequest{
		RefundNo: "AR20261121123458", Amount: 1, Currency: "CNY",
		Configuration: createConfig(merchant, platform, gateway.URL, map[string]string{"mode": "native"}),
	})
	if err == nil {
		t.Fatal("缺少原交易号应被拒")
	}
}

// TestOrgDateDerivesFromTradeNumberPrefix covers the date part of the original
// transaction reference, including the fallback for a trade number that does not
// carry our timestamp prefix.
func TestOrgDateDerivesFromTradeNumberPrefix(t *testing.T) {
	plugin := New(nil)
	plugin.now = fixedNow
	if got := plugin.reqDate(); got != "20261208" {
		t.Fatalf("req_date=%q want %q", got, "20261208")
	}
	if got := orgDate("202611152200000001", plugin.now()); got != "20261115" {
		t.Errorf("orgDate(timestamped)=%q", got)
	}
	// 渠道自己给的交易号可能不是我们的时间戳格式，回退到当天。
	if got := orgDate("HF-SEQ-0001", plugin.now()); got != "20261208" {
		t.Errorf("orgDate(foreign)=%q", got)
	}
}
