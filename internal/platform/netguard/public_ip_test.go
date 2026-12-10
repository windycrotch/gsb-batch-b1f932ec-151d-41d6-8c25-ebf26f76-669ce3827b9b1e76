package netguard

import (
	"net"
	"net/url"
	"testing"
)

// TestPublicIPNotTreatedAsInternal pins the case a merchant reported: a plain
// public IPv4 (189.105.117.47) must be accepted as a notify_url host. If this
// ever starts failing, the classification of public ranges broke.
func TestPublicIPNotTreatedAsInternal(t *testing.T) {
	for _, raw := range []string{
		"https://189.105.117.47",
		"http://189.105.117.47/notify",
		"https://189.105.117.47:8443/cb",
		"https://8.8.8.8",
		"https://203.0.113.10/path",
	} {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("%s: parse: %v", raw, err)
		}
		if err := ValidateURL(parsed); err != nil {
			t.Fatalf("%s 应放行，却被拒：%v", raw, err)
		}
		if IsLocalTarget(raw) {
			t.Fatalf("%s 不应被判定为本机/内网", raw)
		}
	}
	if ip := net.ParseIP("189.105.117.47"); ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified() {
		t.Fatalf("189.105.117.47 被 Go 归为私有/回环，分类假设不成立")
	}
}
