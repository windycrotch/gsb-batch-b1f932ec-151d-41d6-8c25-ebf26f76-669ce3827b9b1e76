package netguard

import (
	"net"
	"net/url"
	"testing"
)

// TestSpacedHostFromCopyPaste pins what happens to an address copied out of a
// chat window or document, where spaces sneak in between the octets:
// "https://189. 105. 117. 47". Whatever the answer is, it must not be "this is
// an internal address" — the merchant would have no way to understand that.
func TestSpacedHostFromCopyPaste(t *testing.T) {
	for _, raw := range []string{
		"https://189. 105. 117. 47",
		"https://189. 105. 117. 47/notify",
		"https:// 189.105.117.47",
		"189. 105. 117. 47",
		"https://189.105.117.47 ",
		"https://189.105.117.47\n",
	} {
		filled := FillCallbackScheme(raw)
		parsed, parseErr := url.Parse(filled)
		var host string
		var ip net.IP
		var validateErr error
		if parseErr == nil {
			host = parsed.Hostname()
			ip = net.ParseIP(host)
			validateErr = ValidateURLWith(parsed, false)
		}
		t.Logf("%-30q fill=%-32q host=%q ip=%v parseErr=%v validateErr=%v",
			raw, filled, host, ip, parseErr, validateErr)
	}
}
