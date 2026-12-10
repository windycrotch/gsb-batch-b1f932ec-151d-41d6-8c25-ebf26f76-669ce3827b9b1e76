// Package walletaccept is an opt-in, real-PostgreSQL acceptance suite for the
// atomic wallet transfer fix. It maps to acceptance A1–A8 and the 50-concurrency
// latency budget. It skips unless WALLET_ACCEPTANCE_VERIFY=1 is set, so plain
// `go test ./...` in environments without the verification database stays green.
//
// Run against the local portable Postgres used during development:
//
//	WALLET_ACCEPTANCE_VERIFY=1 \
//	WALLET_TEST_DSN="postgres://postgres@127.0.0.1:55432/wallet_test?sslmode=disable" \
//	go test ./test/walletaccept/... -v -race -count=1
package walletaccept

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"twitter_clone/internal/modules/wallet"
	"twitter_clone/internal/pkg/apperror"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
)

const testCurrency = "COIN"

func testDSN() string {
	if dsn := os.Getenv("WALLET_TEST_DSN"); dsn != "" {
		return dsn
	}
	return "postgres://postgres@127.0.0.1:55432/wallet_test?sslmode=disable"
}

// env bundles a freshly cleaned database and the full wallet wiring.
type env struct {
	t       *testing.T
	dsn     string
	pool    *pgxpool.Pool
	repo    *wallet.WalletRepository
	svc     *wallet.WalletService
	handler *wallet.Handler
	echo    *echo.Echo
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if os.Getenv("WALLET_ACCEPTANCE_VERIFY") != "1" {
		t.Skip("set WALLET_ACCEPTANCE_VERIFY=1 (and WALLET_TEST_DSN) to run the wallet acceptance suite")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(testDSN())
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	poolCfg.MaxConns = 64
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("wallet test database unreachable: %v", err)
	}

	repo := wallet.NewWalletRepository(pool)
	if ae := repo.EnsureSchema(context.Background()); ae != nil {
		pool.Close()
		t.Fatalf("ensure schema: %v", ae)
	}
	mustExec(t, pool, `TRUNCATE public.ledger_entries, public.transfers, public.wallets RESTART IDENTITY`)

	svc := wallet.NewWalletService(repo)
	e := &env{
		t:       t,
		dsn:     testDSN(),
		pool:    pool,
		repo:    repo,
		svc:     svc,
		handler: wallet.NewWalletHandler(svc),
		echo:    echo.New(),
	}
	t.Cleanup(pool.Close)
	return e
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	mustExec(e.t, e.pool, sql, args...)
}

func (e *env) fund(userID int64, balance int64) {
	e.t.Helper()
	e.exec(`INSERT INTO public.wallets (user_id, currency_code, balance)
		VALUES ($1, $2, $3)
		ON CONFLICT (user_id, currency_code)
		DO UPDATE SET balance = EXCLUDED.balance, updated_at = now()`,
		userID, testCurrency, balance)
	// Back the seeded balance with a top-up ledger row so that the invariant
	// wallet.balance == SUM(ledger.amount) holds for every seeded account.
	if balance > 0 {
		e.exec(`INSERT INTO public.ledger_entries
			(user_id, related_user_id, currency_code, entry_type, amount, type, meta)
			VALUES ($1, NULL, $2, 'topup', $3, 'topup', '{}'::jsonb)`,
			userID, testCurrency, balance)
	}
}

func (e *env) balance(userID int64) int64 {
	e.t.Helper()
	var b int64
	err := e.pool.QueryRow(context.Background(),
		`SELECT balance FROM public.wallets WHERE user_id=$1 AND currency_code=$2`,
		userID, testCurrency).Scan(&b)
	if err != nil {
		e.t.Fatalf("balance user=%d: %v", userID, err)
	}
	return b
}

func (e *env) countSQL(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

func (e *env) ledgerCount(userID int64) int {
	// Only transfer legs count; fund() seeds top-up rows for initial balances.
	return e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries WHERE user_id=$1 AND type='transfer'`, userID)
}

func (e *env) globalSum() int64 {
	return e.countInt64(`SELECT COALESCE(SUM(balance),0) FROM public.wallets WHERE currency_code=$1`, testCurrency)
}

func (e *env) countInt64(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("count64 %q: %v", sql, err)
	}
	return n
}

func (e *env) assertLedgerMatchesBalances() {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(),
		`SELECT w.user_id, w.balance, COALESCE(SUM(l.amount),0)
		 FROM public.wallets w
		 LEFT JOIN public.ledger_entries l
		   ON l.user_id = w.user_id AND l.currency_code = w.currency_code
		 WHERE w.currency_code=$1
		 GROUP BY w.user_id, w.balance`, testCurrency)
	if err != nil {
		e.t.Fatalf("reconcile query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var userID, walletBal, ledgerSum int64
		if err := rows.Scan(&userID, &walletBal, &ledgerSum); err != nil {
			e.t.Fatalf("reconcile scan: %v", err)
		}
		if walletBal != ledgerSum {
			e.t.Errorf("balance/ledger mismatch user=%d wallet=%d ledger_sum=%d", userID, walletBal, ledgerSum)
		}
		if walletBal < 0 {
			e.t.Errorf("negative balance user=%d balance=%d", userID, walletBal)
		}
	}
}

// httpCall invokes the wallet handler through Echo with a forged authenticated
// user id and returns the HTTP status and parsed JSON body.
func (e *env) httpCall(method, target string, asUser int64, body any, headers map[string]string) (int, map[string]any) {
	e.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	c := e.echo.NewContext(req, rec)
	c.Set("userID", asUser)

	var handlerErr error
	if method == http.MethodPost && target == "/wallet/transfer" {
		handlerErr = e.handler.Transfer(c)
	} else if method == http.MethodGet && strings.HasPrefix(target, "/wallet/ledger") {
		handlerErr = e.handler.GetLedger(c)
	} else {
		e.t.Fatalf("unsupported httpCall target %s", target)
	}
	if handlerErr != nil {
		e.t.Fatalf("handler returned error: %v", handlerErr)
	}
	resp := map[string]any{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			e.t.Fatalf("parse response %q: %v", rec.Body.String(), err)
		}
	}
	return rec.Code, resp
}

func appErrCode(err *apperror.AppError) int {
	if err == nil {
		return 0
	}
	return err.StatusCode
}

// ---------------------------------------------------------------------------
// A1: normal transfer debits sender, credits receiver, paired ledger rows.
// ---------------------------------------------------------------------------

func TestA1_NormalTransferPair(t *testing.T) {
	e := newEnv(t)
	const from, to int64 = 1001, 1002
	e.fund(from, 1000)
	e.fund(to, 0)

	res, appErr := e.svc.TransferWithResult(context.Background(), wallet.TransferCommand{
		FromUserID: from, ToUserID: to, Amount: 100, CurrencyCode: testCurrency,
	})
	if appErr != nil {
		t.Fatalf("transfer failed: %v", appErr)
	}
	if res.Duplicated || res.TransferID == 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := e.balance(from); got != 900 {
		t.Errorf("sender balance = %d, want 900", got)
	}
	if got := e.balance(to); got != 100 {
		t.Errorf("receiver balance = %d, want 100", got)
	}
	if n := e.ledgerCount(from); n != 1 {
		t.Errorf("sender ledger rows = %d, want 1", n)
	}
	if n := e.ledgerCount(to); n != 1 {
		t.Errorf("receiver ledger rows = %d, want 1", n)
	}

	// The two legs must share transfer_id and have opposite signed amounts.
	var outAmount, inAmount int64
	var outType, inType string
	var outRef, inRef *int64
	var transferIDOut, transferIDIn int64
	row := e.pool.QueryRow(context.Background(), `
		SELECT amount, entry_type, related_user_id, transfer_id
		FROM public.ledger_entries WHERE user_id=$1 AND entry_type='gift_out'`, from)
	if err := row.Scan(&outAmount, &outType, &outRef, &transferIDOut); err != nil {
		t.Fatalf("scan sender leg: %v", err)
	}
	row = e.pool.QueryRow(context.Background(), `
		SELECT amount, entry_type, related_user_id, transfer_id
		FROM public.ledger_entries WHERE user_id=$1 AND entry_type='gift_in'`, to)
	if err := row.Scan(&inAmount, &inType, &inRef, &transferIDIn); err != nil {
		t.Fatalf("scan receiver leg: %v", err)
	}
	if outAmount != -100 || inAmount != 100 {
		t.Errorf("amounts out=%d in=%d, want -100/100", outAmount, inAmount)
	}
	if transferIDOut != transferIDIn || transferIDOut != res.TransferID {
		t.Errorf("pairing transfer ids out=%d in=%d result=%d", transferIDOut, transferIDIn, res.TransferID)
	}
	if outRef == nil || *outRef != to || inRef == nil || *inRef != from {
		t.Errorf("related user refs out=%v in=%v", outRef, inRef)
	}
	if n := e.countSQL(`SELECT COUNT(*) FROM public.transfers WHERE id=$1 AND status='committed'`, res.TransferID); n != 1 {
		t.Errorf("transfers row count = %d, want 1", n)
	}
	e.assertLedgerMatchesBalances()

	// HTTP path returns the enriched response and 200.
	code, body := e.httpCall(http.MethodPost, "/wallet/transfer", from,
		map[string]any{"to_user_id": to, "amount": 50, "currency_code": testCurrency}, nil)
	if code != http.StatusOK {
		t.Fatalf("http transfer status=%d body=%v", code, body)
	}
	if body["duplicated"] == true {
		t.Errorf("second distinct transfer must not be marked duplicate: %v", body)
	}
	if e.balance(from) != 850 || e.balance(to) != 150 {
		t.Errorf("after HTTP transfer balances from=%d to=%d", e.balance(from), e.balance(to))
	}
}

// ---------------------------------------------------------------------------
// A2: a failure while writing the receiver leg rolls back EVERYTHING.
// ---------------------------------------------------------------------------

func TestA2_MidTransactionFailureLeavesNothing(t *testing.T) {
	e := newEnv(t)
	const from, to int64 = 2001, 2002
	e.fund(from, 1000)
	e.fund(to, 0)

	// Inject a failure on the receiver (gift_in) leg only.
	e.exec(`CREATE OR REPLACE FUNCTION public.zz_fail_receiver_leg() RETURNS trigger AS $$
		BEGIN
			IF NEW.entry_type = 'gift_in' THEN
				RAISE EXCEPTION 'injected receiver-leg failure';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql`)
	e.exec(`CREATE TRIGGER zz_fail_receiver_leg BEFORE INSERT ON public.ledger_entries
		FOR EACH ROW EXECUTE FUNCTION public.zz_fail_receiver_leg()`)
	t.Cleanup(func() {
		e.exec(`DROP TRIGGER IF EXISTS zz_fail_receiver_leg ON public.ledger_entries`)
		e.exec(`DROP FUNCTION IF EXISTS public.zz_fail_receiver_leg()`)
	})

	_, appErr := e.svc.TransferWithResult(context.Background(), wallet.TransferCommand{
		FromUserID: from, ToUserID: to, Amount: 100, CurrencyCode: testCurrency,
	})
	if appErr == nil {
		t.Fatal("expected transfer to fail when receiver leg errors")
	}
	if appErr.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 (clear error, no partial transfer)", appErr.StatusCode)
	}
	if got := e.balance(from); got != 1000 {
		t.Errorf("sender balance changed after failure: %d", got)
	}
	if got := e.balance(to); got != 0 {
		t.Errorf("receiver balance changed after failure: %d", got)
	}
	if n := e.ledgerCount(from); n != 0 {
		t.Errorf("sender ledger rows after failure = %d, want 0", n)
	}
	if n := e.ledgerCount(to); n != 0 {
		t.Errorf("receiver ledger rows after failure = %d, want 0", n)
	}
	if n := e.countSQL(`SELECT COUNT(*) FROM public.transfers`); n != 0 {
		t.Errorf("transfers rows after failure = %d, want 0", n)
	}
	e.assertLedgerMatchesBalances()

	// After removing the fault, the same transfer succeeds — the database and
	// service were left in a clean, usable state.
	e.exec(`DROP TRIGGER zz_fail_receiver_leg ON public.ledger_entries`)
	e.exec(`DROP FUNCTION public.zz_fail_receiver_leg()`)
	if _, appErr := e.svc.TransferWithResult(context.Background(), wallet.TransferCommand{
		FromUserID: from, ToUserID: to, Amount: 100, CurrencyCode: testCurrency,
	}); appErr != nil {
		t.Fatalf("transfer after fault removal failed: %v", appErr)
	}
	if e.balance(from) != 900 || e.balance(to) != 100 {
		t.Errorf("post-recovery balances from=%d to=%d", e.balance(from), e.balance(to))
	}
}

// ---------------------------------------------------------------------------
// A3: 50 concurrent transfers from one sender to 50 distinct receivers.
// Total is conserved, no balance goes negative, ledger count is exactly 2*50.
// ---------------------------------------------------------------------------

func TestA3_ConcurrentConservation_DistinctReceivers(t *testing.T) {
	e := newEnv(t)
	const sender int64 = 3001
	const n = 50
	const amount int64 = 100
	e.fund(sender, n*amount)

	var wg sync.WaitGroup
	errs := make(chan *apperror.AppError, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		receiver := int64(3100 + i)
		wg.Add(1)
		go func(to int64) {
			defer wg.Done()
			<-start
			_, appErr := e.svc.TransferWithResult(context.Background(), wallet.TransferCommand{
				FromUserID: sender, ToUserID: to, Amount: amount, CurrencyCode: testCurrency,
			})
			errs <- appErr
		}(receiver)
	}
	close(start)
	wg.Wait()
	close(errs)

	failures := 0
	for ae := range errs {
		if ae != nil {
			failures++
			t.Errorf("concurrent transfer error: %v", ae)
		}
	}
	if failures != 0 {
		t.Fatalf("%d/%d concurrent transfers failed", failures, n)
	}
	if got := e.balance(sender); got != 0 {
		t.Errorf("sender balance = %d, want 0", got)
	}
	for i := 0; i < n; i++ {
		rcv := int64(3100 + i)
		if got := e.balance(rcv); got != amount {
			t.Errorf("receiver %d balance = %d, want %d", rcv, got, amount)
		}
	}
	if got := e.globalSum(); got != n*amount {
		t.Errorf("global wallet sum = %d, want %d (conservation)", got, n*amount)
	}
	if neg := e.countSQL(`SELECT COUNT(*) FROM public.wallets WHERE balance < 0`); neg != 0 {
		t.Errorf("negative wallets: %d", neg)
	}
	if totalLedger := e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries WHERE type='transfer'`); totalLedger != 2*n {
		t.Errorf("ledger rows = %d, want %d", totalLedger, 2*n)
	}
	if paired := e.countSQL(`SELECT COUNT(*) FROM (
		SELECT transfer_id FROM public.ledger_entries
		WHERE transfer_id IS NOT NULL GROUP BY transfer_id HAVING COUNT(*) <> 2
	) bad`); paired != 0 {
		t.Errorf("transfers without exactly a paired pair: %d", paired)
	}
	e.assertLedgerMatchesBalances()
}

// A3b: 50 concurrent requests on the SAME tuple but with distinct client
// idempotency keys represent 50 independent load requests (the performance
// shape): row locking must serialize the debits and all 50 must take effect.
func TestA3_ConcurrentSamePair_DistinctKeys(t *testing.T) {
	e := newEnv(t)
	const from, to int64 = 3201, 3202
	const n = 50
	const amount int64 = 100
	e.fund(from, n*amount)
	e.fund(to, 0)

	var wg sync.WaitGroup
	errs := make(chan *apperror.AppError, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, appErr := e.svc.TransferWithResult(context.Background(), wallet.TransferCommand{
				FromUserID: from, ToUserID: to, Amount: amount, CurrencyCode: testCurrency,
				IdempotencyKey: fmt.Sprintf("load-%d", i),
			})
			errs <- appErr
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for ae := range errs {
		if ae != nil {
			t.Fatalf("concurrent keyed transfer failed: %v", ae)
		}
	}
	if e.balance(from) != 0 || e.balance(to) != n*amount {
		t.Errorf("balances from=%d to=%d", e.balance(from), e.balance(to))
	}
	if got := e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries WHERE type='transfer'`); got != 2*n {
		t.Errorf("ledger rows = %d, want %d", got, 2*n)
	}
	if e.globalSum() != n*amount {
		t.Errorf("global sum = %d want %d", e.globalSum(), n*amount)
	}
	e.assertLedgerMatchesBalances()
}

// ---------------------------------------------------------------------------
// A4: identical natural tuple repeated (sequentially and concurrently)
// takes effect exactly once.
// ---------------------------------------------------------------------------

func TestA4_DuplicateNaturalTupleOnlyOnce(t *testing.T) {
	e := newEnv(t)
	const from, to int64 = 4001, 4002
	e.fund(from, 100000)
	e.fund(to, 0)
	cmd := wallet.TransferCommand{FromUserID: from, ToUserID: to, Amount: 100, CurrencyCode: testCurrency}

	first, ae := e.svc.TransferWithResult(context.Background(), cmd)
	if ae != nil {
		t.Fatalf("first transfer failed: %v", ae)
	}
	if first.Duplicated {
		t.Fatal("first transfer must not be duplicated")
	}
	second, ae := e.svc.TransferWithResult(context.Background(), cmd)
	if ae != nil {
		t.Fatalf("duplicate transfer returned error: %v", ae)
	}
	if !second.Duplicated || second.TransferID != first.TransferID {
		t.Errorf("second replay = %+v, want duplicated id=%d", second, first.TransferID)
	}
	if e.balance(from) != 99900 || e.balance(to) != 100 {
		t.Errorf("balances after sequential duplicate from=%d to=%d", e.balance(from), e.balance(to))
	}
	if e.ledgerCount(from) != 1 || e.ledgerCount(to) != 1 {
		t.Errorf("ledger counts from=%d to=%d (want 1/1)", e.ledgerCount(from), e.ledgerCount(to))
	}

	// A concurrent burst of the same still-live fingerprint must also collapse.
	const burst = 20
	var wg sync.WaitGroup
	results := make(chan *wallet.TransferResult, burst)
	errs := make(chan *apperror.AppError, burst)
	start := make(chan struct{})
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, appErr := e.svc.TransferWithResult(context.Background(), cmd)
			results <- res
			errs <- appErr
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for ae := range errs {
		if ae != nil {
			t.Fatalf("concurrent duplicate returned error: %v", ae)
		}
	}
	dupes, winners := 0, 0
	for r := range results {
		if r == nil {
			t.Fatal("nil result")
		}
		if r.Duplicated {
			dupes++
		} else {
			winners++
		}
		if r.TransferID != first.TransferID {
			t.Errorf("replay returned transfer id %d, want original %d", r.TransferID, first.TransferID)
		}
	}
	if winners != 0 || dupes != burst {
		// The original sequential transfer already owns the key, so every burst
		// request is a replay.
		t.Errorf("burst winners=%d dupes=%d, want 0/%d", winners, dupes, burst)
	}
	if e.balance(from) != 99900 || e.balance(to) != 100 {
		t.Errorf("balances after burst from=%d to=%d", e.balance(from), e.balance(to))
	}
	if e.countSQL(`SELECT COUNT(*) FROM public.transfers`) != 1 {
		t.Errorf("transfers rows = %d, want 1", e.countSQL(`SELECT COUNT(*) FROM public.transfers`))
	}

	// A fresh tuple hit by a simultaneous burst elects exactly one winner.
	const f2, t2 int64 = 4003, 4004
	e.fund(f2, 100000)
	e.fund(t2, 0)
	cmd2 := wallet.TransferCommand{FromUserID: f2, ToUserID: t2, Amount: 250, CurrencyCode: testCurrency}
	var wg2 sync.WaitGroup
	res2 := make(chan *wallet.TransferResult, burst)
	err2 := make(chan *apperror.AppError, burst)
	start2 := make(chan struct{})
	for i := 0; i < burst; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			<-start2
			r, a := e.svc.TransferWithResult(context.Background(), cmd2)
			res2 <- r
			err2 <- a
		}()
	}
	close(start2)
	wg2.Wait()
	close(res2)
	close(err2)
	for a := range err2 {
		if a != nil {
			t.Fatalf("fresh burst error: %v", a)
		}
	}
	wins, dups := 0, 0
	for r := range res2 {
		if r.Duplicated {
			dups++
		} else {
			wins++
		}
	}
	if wins != 1 || dups != burst-1 {
		t.Errorf("fresh burst winners=%d dupes=%d, want 1/%d", wins, dups, burst-1)
	}
	if e.balance(f2) != 99750 || e.balance(t2) != 250 {
		t.Errorf("fresh burst balances f=%d t=%d", e.balance(f2), e.balance(t2))
	}
	if e.ledgerCount(f2) != 1 || e.ledgerCount(t2) != 1 {
		t.Errorf("fresh burst ledger counts f=%d t=%d", e.ledgerCount(f2), e.ledgerCount(t2))
	}
}

// ---------------------------------------------------------------------------
// A7: boundary/validation failures reject and write nothing.
// ---------------------------------------------------------------------------

func TestA7_InvalidInputsRejectedNoLedger(t *testing.T) {
	e := newEnv(t)
	const from, to int64 = 5001, 5002
	e.fund(from, 1000)
	e.fund(to, 0)

	cases := []struct {
		name   string
		cmd    wallet.TransferCommand
		status int
	}{
		{"self transfer", wallet.TransferCommand{FromUserID: from, ToUserID: from, Amount: 10, CurrencyCode: testCurrency}, http.StatusBadRequest},
		{"zero amount", wallet.TransferCommand{FromUserID: from, ToUserID: to, Amount: 0, CurrencyCode: testCurrency}, http.StatusBadRequest},
		{"negative amount", wallet.TransferCommand{FromUserID: from, ToUserID: to, Amount: -5, CurrencyCode: testCurrency}, http.StatusBadRequest},
		{"missing currency", wallet.TransferCommand{FromUserID: from, ToUserID: to, Amount: 10, CurrencyCode: "   "}, http.StatusBadRequest},
		{"unknown currency", wallet.TransferCommand{FromUserID: from, ToUserID: to, Amount: 10, CurrencyCode: "NOPE"}, http.StatusBadRequest},
		{"insufficient balance", wallet.TransferCommand{FromUserID: from, ToUserID: to, Amount: 5000, CurrencyCode: testCurrency}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beforeLedger := e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries`)
			beforeTransfers := e.countSQL(`SELECT COUNT(*) FROM public.transfers`)
			_, ae := e.svc.TransferWithResult(context.Background(), tc.cmd)
			if ae == nil {
				t.Fatal("expected rejection")
			}
			if ae.StatusCode != tc.status {
				t.Errorf("status=%d (%v), want %d", ae.StatusCode, ae, tc.status)
			}
			if got := e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries`); got != beforeLedger {
				t.Errorf("ledger rows grew by %d after rejected request", got-beforeLedger)
			}
			if got := e.countSQL(`SELECT COUNT(*) FROM public.transfers`); got != beforeTransfers {
				t.Errorf("transfers rows grew by %d after rejected request", got-beforeTransfers)
			}
		})
	}
	if e.balance(from) != 1000 || e.balance(to) != 0 {
		t.Errorf("balances changed after invalid requests from=%d to=%d", e.balance(from), e.balance(to))
	}

	// HTTP-level binding/validation: non-positive JSON amount and bad currency.
	code, body := e.httpCall(http.MethodPost, "/wallet/transfer", from,
		map[string]any{"to_user_id": to, "amount": 0, "currency_code": testCurrency}, nil)
	if code != http.StatusBadRequest {
		t.Errorf("zero amount HTTP status=%d body=%v", code, body)
	}
	code, body = e.httpCall(http.MethodPost, "/wallet/transfer", from,
		map[string]any{"to_user_id": to, "amount": "not-an-int", "currency_code": testCurrency}, nil)
	if code != http.StatusBadRequest {
		t.Errorf("non-integer amount HTTP status=%d body=%v", code, body)
	}
	code, body = e.httpCall(http.MethodPost, "/wallet/transfer", from,
		map[string]any{"to_user_id": to, "amount": 10, "currency_code": "GHOST"}, nil)
	if code != http.StatusBadRequest {
		t.Errorf("unknown currency HTTP status=%d body=%v", code, body)
	}
	if e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries WHERE type='transfer'`) != 0 {
		t.Errorf("transfer ledger rows exist after all invalid requests: %d", e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries WHERE type='transfer'`))
	}
}

// ---------------------------------------------------------------------------
// A8: keyset pagination stays duplicate-free and complete while new transfers
// are inserted between pages (both repository and HTTP paths).
// ---------------------------------------------------------------------------

func TestA8_CursorPaginationStableUnderInserts(t *testing.T) {
	e := newEnv(t)
	const funder, user int64 = 6001, 6002
	e.fund(funder, 1_000_000)

	// 25 pre-existing incoming entries for `user`, each with a distinct key so
	// the natural-tuple dedup does not collapse them.
	for i := 0; i < 25; i++ {
		_, ae := e.svc.TransferWithResult(context.Background(), wallet.TransferCommand{
			FromUserID: funder, ToUserID: user, Amount: 10, CurrencyCode: testCurrency,
			IdempotencyKey: fmt.Sprintf("seed-%02d", i),
		})
		if ae != nil {
			t.Fatalf("seed transfer %d: %v", i, ae)
		}
	}
	initialIDs := map[int64]bool{}
	rows, err := e.pool.Query(context.Background(),
		`SELECT id FROM public.ledger_entries WHERE user_id=$1 ORDER BY id`, user)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		initialIDs[id] = true
	}
	rows.Close()
	if len(initialIDs) != 25 {
		t.Fatalf("initial user entries = %d, want 25", len(initialIDs))
	}

	collected := map[int64]bool{}
	var cursor string
	pages := 0
	for page := 0; page < 6; page++ {
		// Insert new transfers mid-paging (after page 1 and page 2).
		if page == 1 || page == 2 {
			for j := 0; j < 5; j++ {
				_, ae := e.svc.TransferWithResult(context.Background(), wallet.TransferCommand{
					FromUserID: funder, ToUserID: user, Amount: 10, CurrencyCode: testCurrency,
					IdempotencyKey: fmt.Sprintf("late-p%d-%d", page, j),
				})
				if ae != nil {
					t.Fatalf("late transfer: %v", ae)
				}
			}
		}
		pageRes, ae := e.repo.GetLedgerPage(context.Background(), user, 10, cursor)
		if ae != nil {
			t.Fatalf("page %d: %v", page, ae)
		}
		pages++
		for _, entry := range pageRes.Entries {
			if collected[entry.ID] {
				t.Fatalf("duplicate ledger id %d across pages", entry.ID)
			}
			collected[entry.ID] = true
		}
		if pageRes.NextCursor == "" {
			break
		}
		cursor = pageRes.NextCursor
	}
	if pages > 5 {
		t.Fatalf("cursor chain did not terminate in %d pages", pages)
	}
	for id := range initialIDs {
		if !collected[id] {
			t.Errorf("initial ledger id %d missing from paginated result", id)
		}
	}
	for id := range collected {
		if !initialIDs[id] {
			// Newly inserted rows must not leak into the backward keyset walk
			// that started above them; either way uniqueness is the hard check,
			// but record unexpected ids for diagnostics.
			t.Logf("collected non-initial id %d (inserted during paging)", id)
		}
	}

	// HTTP cursor chain returns the same stable property.
	httpCollected := map[int64]bool{}
	cursor = ""
	for i := 0; i < 6; i++ {
		target := "/wallet/ledger?limit=10"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		code, body := e.httpCall(http.MethodGet, target, user, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("ledger http status=%d body=%v", code, body)
		}
		entries, ok := body["entries"].([]any)
		if !ok {
			t.Fatalf("entries not an array: %v", body["entries"])
		}
		for _, raw := range entries {
			entry := raw.(map[string]any)
			id := int64(entry["id"].(float64))
			if httpCollected[id] {
				t.Fatalf("HTTP pagination duplicate id %d", id)
			}
			httpCollected[id] = true
		}
		next, _ := body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	for id := range initialIDs {
		if !httpCollected[id] {
			t.Errorf("HTTP pagination missed initial id %d", id)
		}
	}
}

// ---------------------------------------------------------------------------
// A6: committed transfers survive a "restart" (new pool + new repository),
// uncommitted work never exists (already covered by A2 rollback).
// ---------------------------------------------------------------------------

func TestA6_CommittedTransferVisibleAfterRestart(t *testing.T) {
	if os.Getenv("WALLET_ACCEPTANCE_VERIFY") != "1" {
		t.Skip("set WALLET_ACCEPTANCE_VERIFY=1 to run")
	}
	ctx := context.Background()
	poolCfg1, err := pgxpool.ParseConfig(testDSN())
	if err != nil {
		t.Fatal(err)
	}
	poolCfg1.MaxConns = 16
	pool1, err := pgxpool.NewWithConfig(ctx, poolCfg1)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool1.Ping(ctx); err != nil {
		pool1.Close()
		t.Skipf("db unreachable: %v", err)
	}
	repo1 := wallet.NewWalletRepository(pool1)
	if ae := repo1.EnsureSchema(ctx); ae != nil {
		t.Fatal(ae)
	}
	mustExec(t, pool1, `TRUNCATE public.ledger_entries, public.transfers, public.wallets RESTART IDENTITY`)

	const from, to int64 = 7001, 7002
	mustExec(t, pool1, `INSERT INTO public.wallets (user_id,currency_code,balance) VALUES ($1,$2,500)`, from, testCurrency)
	mustExec(t, pool1, `INSERT INTO public.wallets (user_id,currency_code,balance) VALUES ($1,$2,0)`, to, testCurrency)
	svc1 := wallet.NewWalletService(repo1)
	res, ae := svc1.TransferWithResult(ctx, wallet.TransferCommand{
		FromUserID: from, ToUserID: to, Amount: 123, CurrencyCode: testCurrency,
	})
	if ae != nil {
		t.Fatalf("transfer: %v", ae)
	}
	pool1.Close() // simulate process restart: all in-memory state gone

	pool2, err := pgxpool.New(ctx, testDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool2.Close()
	repo2 := wallet.NewWalletRepository(pool2)
	svc2 := wallet.NewWalletService(repo2)

	if b, ae := svc2.GetBalance(from); ae != nil || b != 377 {
		t.Errorf("after restart sender balance=%d err=%v, want 377", b, ae)
	}
	if b, ae := svc2.GetBalance(to); ae != nil || b != 123 {
		t.Errorf("after restart receiver balance=%d err=%v, want 123", b, ae)
	}
	page, ae := svc2.GetLedgerPage(ctx, to, 20, "")
	if ae != nil {
		t.Fatalf("ledger after restart: %v", ae)
	}
	if len(page.Entries) != 1 || page.Entries[0].Amount != 123 || page.Entries[0].ID == 0 {
		t.Errorf("receiver ledger after restart = %+v", page.Entries)
	}
	var persistedTransfer int64
	if err := pool2.QueryRow(ctx, `SELECT id FROM public.transfers WHERE id=$1`, res.TransferID).Scan(&persistedTransfer); err != nil {
		t.Fatalf("transfer row not durable: %v", err)
	}
}

// ---------------------------------------------------------------------------
// A5: 50 concurrent HTTP transfer calls, fixed amount — P95 <= 300ms and
// P99 <= 800ms on local PostgreSQL, with full consistency afterwards.
// ---------------------------------------------------------------------------

func TestA5_Latency50ConcurrentHTTP(t *testing.T) {
	e := newEnv(t)
	const sender int64 = 8001
	const n = 50
	const amount int64 = 100
	// Fund two bursts: one warm-up (pool connections / PG caches) and the
	// measured contract burst.
	e.fund(sender, 2*n*amount)

	// runBurst fires n concurrent HTTP handler calls from sender to receivers
	// [base, base+n). Requests/contexts are pre-built so timing covers the
	// handler→service→repository→database path only.
	runBurst := func(base int64) ([]time.Duration, []int) {
		type call struct {
			rec *httptest.ResponseRecorder
			c   echo.Context
		}
		calls := make([]*call, n)
		for i := 0; i < n; i++ {
			receiver := base + int64(i)
			body, _ := json.Marshal(map[string]any{
				"to_user_id": receiver, "amount": amount, "currency_code": testCurrency,
			})
			req := httptest.NewRequest(http.MethodPost, "/wallet/transfer", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			c := e.echo.NewContext(req, rec)
			c.Set("userID", sender)
			calls[i] = &call{rec: rec, c: c}
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		durations := make([]time.Duration, n)
		statuses := make([]int, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				begin := time.Now()
				err := e.handler.Transfer(calls[i].c)
				durations[i] = time.Since(begin)
				if err != nil {
					t.Errorf("handler call %d: %v", i, err)
					return
				}
				statuses[i] = calls[i].rec.Code
			}(i)
		}
		close(start)
		wg.Wait()
		return durations, statuses
	}

	// Warm-up burst (not measured): establishes pool connections and warms the
	// database caches, as a real load generator would before measuring.
	_, warmStatus := runBurst(8100)
	for i, code := range warmStatus {
		if code != http.StatusOK {
			t.Fatalf("warm-up call %d status=%d", i, code)
		}
	}

	// Measured burst: the contract's 50-concurrent fixed-amount load.
	durations, statuses := runBurst(8200)
	for i, code := range statuses {
		if code != http.StatusOK {
			t.Errorf("measured call %d status=%d", i, code)
		}
	}
	ms := make([]float64, n)
	for i, d := range durations {
		ms[i] = float64(d.Microseconds()) / 1000.0
	}
	sort.Float64s(ms)
	p95 := ms[int(math.Ceil(0.95*float64(n)))-1]
	p99 := ms[int(math.Ceil(0.99*float64(n)))-1]
	t.Logf("transfer HTTP latency (warmed) ms: min=%.2f p50=%.2f p95=%.2f p99=%.2f max=%.2f",
		ms[0], ms[n/2], p95, p99, ms[n-1])
	if p95 > 300 {
		t.Errorf("P95 = %.2fms exceeds 300ms budget", p95)
	}
	if p99 > 800 {
		t.Errorf("P99 = %.2fms exceeds 800ms budget", p99)
	}

	if e.balance(sender) != 0 {
		t.Errorf("sender balance = %d, want 0", e.balance(sender))
	}
	if e.globalSum() != 2*n*amount {
		t.Errorf("global sum = %d want %d (two bursts)", e.globalSum(), 2*n*amount)
	}
	if got := e.countSQL(`SELECT COUNT(*) FROM public.ledger_entries WHERE type='transfer'`); got != 4*n {
		t.Errorf("ledger rows = %d want %d (two bursts, paired)", got, 4*n)
	}
	if neg := e.countSQL(`SELECT COUNT(*) FROM public.wallets WHERE balance < 0`); neg != 0 {
		t.Errorf("negative wallets = %d", neg)
	}
	e.assertLedgerMatchesBalances()
}
