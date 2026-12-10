package harness

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/rasadov/EcommerceAPI/pkg/reliability"
)

// atomicInt is a tiny atomic counter usable as a zero-value field/local.
type atomicInt struct {
	v atomic.Int64
}

func (a *atomicInt) Add(n int64) { a.v.Add(n) }
func (a *atomicInt) Load() int64 { return a.v.Load() }

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

func statusOrNil(st *reliability.OrderStateRecord) string {
	if st == nil {
		return "<missing>"
	}
	return st.Status
}

func httpStatusOrErr(resp *http.Response, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return fmt.Sprintf("%d", resp.StatusCode)
}

// allChecksPass reports whether every recorded check passed.
func allChecksPass(s ScenarioResult) bool {
	if len(s.Checks) == 0 {
		return false
	}
	for _, c := range s.Checks {
		if !c.Pass {
			return false
		}
	}
	return true
}
