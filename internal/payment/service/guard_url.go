package service

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"

	"gorixpay/internal/platform/netguard"
)

// URLGuard rejects orders whose notify_url or return_url would make the
// platform issue a request into its own network. It runs before any order row
// is written, so a rejected order leaves nothing behind.
//
// The dialer in netguard enforces the same rule at request time; this guard
// exists so the merchant gets an immediate, actionable error instead of an
// order that silently never notifies.
type URLGuard struct {
	// AllowPrivate permits loopback and private (RFC 1918 / ULA) targets for
	// self-hosted deployments whose merchant site runs on the same host or LAN.
	// Link-local and cloud metadata addresses stay rejected.
	AllowPrivate bool
}

// URLGuardReason is the merchant facing message for a genuinely internal target.
const URLGuardReason = "通知地址或跳转地址不允许指向本机或内网地址"

// 其余拒绝原因各自给一条能照着改的提示：把「忘了写 https://」也报成「指向内网」
// 会让商户以为自己的公网 IP 被误判，实际是地址形状不对。
const (
	urlReasonScheme      = "通知地址必须以 http:// 或 https:// 开头，例如 https://your-domain.com/notify"
	urlReasonSchemeType  = "通知地址只支持 http:// 与 https://，不支持其它协议"
	urlReasonCredentials = "通知地址不能带账号密码，请去掉 URL 里的 user:pass@"
	urlReasonMissingHost = "通知地址缺少主机名，请填写完整地址，例如 https://your-domain.com/notify"
)

func (guard URLGuard) Check(_ context.Context, command CreateCommand) error {
	// 提示里带上字段名与被拒的主机：商户填的地址和我们判定的地址能对上，
	// 客服一眼就能看出差在哪（占位截图、复制粘贴、多打一个字符，或者
	// 出问题的是 return_url 而不是 notify_url）。
	for _, target := range []struct{ field, value string }{
		{"notify_url", command.NotifyURL},
		{"return_url", command.ReturnURL},
	} {
		raw := target.value
		if strings.TrimSpace(raw) == "" {
			continue
		}
		// 缺 scheme 的地址先补全（商户填 189.105.117.47/notify 是常事），
		// 再按 AllowPrivate 的语义判断它是不是内网目标。
		filled := netguard.FillCallbackScheme(raw)
		parsed, err := url.Parse(filled)
		if err != nil {
			reason := urlReasonScheme + " [" + target.field + "]"
			logCallbackRejection(raw, filled, reason)
			return Rejection{Reason: reason}
		}
		if err := netguard.ValidateURLWith(parsed, guard.AllowPrivate); err != nil {
			reason := reasonForCallbackError(err) +
				" [本次提交的 " + target.field + "：" + displayHost(parsed) + "]"
			logCallbackRejection(raw, filled, reason)
			return Rejection{Reason: reason}
		}
	}
	return nil
}

// displayHost is the part of a rejected URL that identifies the target without
// echoing a token that may sit in the query string.
func displayHost(parsed *url.URL) string {
	if parsed == nil {
		return ""
	}
	host := parsed.Host
	if host == "" {
		return parsed.Scheme + ":（无主机）"
	}
	return strings.ToLower(parsed.Scheme) + "://" + host
}

// logCallbackRejection records what was actually submitted. Without this the only
// evidence of a refusal is the merchant's screenshot, and "I filled in the right
// address" cannot be checked against anything.
func logCallbackRejection(raw, filled, reason string) {
	slog.Warn("callback url rejected",
		"raw", raw,
		"normalized", filled,
		"reason", reason,
	)
}

// reasonForCallbackError maps a netguard refusal onto the sentence that tells the
// merchant what to change.
func reasonForCallbackError(err error) string {
	switch {
	case errors.Is(err, netguard.ErrUnsupportedScheme):
		return urlReasonSchemeType
	case errors.Is(err, netguard.ErrEmbeddedCredentials):
		return urlReasonCredentials
	case errors.Is(err, netguard.ErrMissingHost):
		return urlReasonMissingHost
	default:
		return URLGuardReason
	}
}
