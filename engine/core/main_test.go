package core

import (
	"os"
	"testing"

	rizzcrypto "rizzbase/engine/crypto"
)

// testIterations lowers the PBKDF2 cost for this package's tests only. The
// production default of 600,000 rounds makes every project open expensive,
// and this suite opens projects constantly; at full cost it could hit the
// default go test timeout on modest hardware. Benchmarks restore the
// production cost so their timings stay honest.
const testIterations = 1_000

func TestMain(m *testing.M) {
	rizzcrypto.Iterations = testIterations
	os.Exit(m.Run())
}
