package worker

import (
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/davecgh/go-spew/spew"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"

	"errors"
	"sync/atomic"

	"github.com/sirupsen/logrus"
	"github.com/sjtug/lug/pkg/config"
)

func TestNewExternalWorker(t *testing.T) {
	asrt := assert.New(t)
	c := config.RepoConfig{
		"blahblah": "foobar",
		"type":     "external",
	}
	_, err := NewWorker(c, time.Now(), true)
	// worker with no name is not allowed
	asrt.NotNil(err)

	c["name"] = "test_external"
	w, err := NewWorker(c, time.Now(), true)
	// config with name and dummy kv pairs should be allowed
	asrt.Nil(err)

	status := w.GetStatus()
	asrt.True(status.Result)
	asrt.True(status.Idle)
	asrt.NotNil(status.Stderr)
	asrt.NotNil(status.Stdout)
}

func TestNewShellScriptWorker(t *testing.T) {
	var c config.RepoConfig = make(map[string]interface{})
	c["type"] = "shell_script"
	c["name"] = "shell"
	c["script"] = "script"

	asrt := assert.New(t)

	w, _ := NewWorker(c, time.Now(), true)

	asrt.Equal(true, w.GetStatus().Result)
	asrt.Equal("shell_script", w.GetConfig()["type"])
	asrt.Equal("shell", w.GetConfig()["name"])
	asrt.Equal("script", w.GetConfig()["script"])

}

func TestShellScriptWorkerEnvVarsConvert(t *testing.T) {
	type TestCase struct {
		Str          string
		Expected     map[string]string
		ExpectedJSON string
	}
	testCases := []TestCase{
		{
			Str: `
env1: 2
env2: true
env3: false
env4: null
env5: /tmp/bbc`,
			Expected: map[string]string{
				"LUG_env1": "2",
				"LUG_env2": "1",
				"LUG_env5": "/tmp/bbc",
			},
			ExpectedJSON: `{"env1": 2, "env2": true, "env3": false, "env5": "/tmp/bbc"}`,
		},
	}
	asrt := assert.New(t)
	for _, testcase := range testCases {
		cfgViper := viper.New()
		cfgViper.SetConfigType("yaml")
		asrt.Nil(cfgViper.ReadConfig(strings.NewReader(testcase.Str)))
		actual_interfaces := map[string]interface{}{}
		asrt.Nil(cfgViper.Unmarshal(&actual_interfaces))
		actual, err := convertMapToEnvVars(actual_interfaces)
		asrt.Nil(err, spew.Sdump(actual_interfaces)+"\n"+spew.Sdump(cfgViper.AllSettings()))
		asrt.Contains(actual, "LUG_config_json")
		actual_json := actual["LUG_config_json"]
		delete(actual, "LUG_config_json")
		asrt.Equal(testcase.Expected, actual)
		asrt.JSONEq(testcase.ExpectedJSON, actual_json)
	}
}

type dummyExecutor struct {
	RunCnt int32
}

func (d *dummyExecutor) RunOnce(logger *logrus.Entry, utilities []utility) (execResult, error) {
	atomic.AddInt32(&d.RunCnt, 1)
	return execResult{"", ""}, errors.New("dummy error")
}

func TestExecutorInvokeWorker(t *testing.T) {
	asrt := assert.New(t)
	d := &dummyExecutor{}
	cfg := config.RepoConfig{
		"interval":       100,
		"retry":          2,
		"retry_interval": 1,
		"name":           "dummy",
	}
	logrus.SetLevel(logrus.DebugLevel)
	control := make(chan int, 1)
	w, err := NewExecutorInvokeWorker(d, Status{
		Idle:         true,
		Result:       true,
		LastFinished: time.Now().AddDate(-1, -1, -1),
	}, cfg, control)
	asrt.Nil(err)
	go w.RunSync()
	w.TriggerSync()
	// TriggerSync makes the "started" transition observable synchronously.
	status0 := w.GetStatus()
	asrt.False(status0.Idle)
	time.Sleep(time.Millisecond * 100)
	// should be retrying...
	status1 := w.GetStatus()
	asrt.False(status1.Idle)
	asrt.Equal(1, int(atomic.LoadInt32(&d.RunCnt)))
	// retry=2 means two retries after the initial attempt: 3 attempts,
	// separated by two 1s intervals.
	asrt.Eventually(func() bool { return w.GetStatus().Idle }, 3*time.Second, 10*time.Millisecond)
	// should abort..
	status2 := w.GetStatus()
	asrt.True(status2.Idle)
	asrt.False(status2.Result)
	asrt.Equal(3, int(atomic.LoadInt32(&d.RunCnt)))
}

// TestExecutorInvokeWorkerRetryTiming pins the retry contract used by the
// acceptance criteria: retry=3 with retry_interval=1 must spend 3-5 seconds
// failing and must end up idle again.
func TestExecutorInvokeWorkerRetryTiming(t *testing.T) {
	asrt := assert.New(t)
	d := &dummyExecutor{}
	cfg := config.RepoConfig{
		"interval":       100,
		"retry":          3,
		"retry_interval": 1,
		"name":           "dummy",
	}
	control := make(chan int, 1)
	w, err := NewExecutorInvokeWorker(d, Status{
		Idle:         true,
		Result:       true,
		LastFinished: time.Now().AddDate(-1, -1, -1),
	}, cfg, control)
	asrt.Nil(err)
	go w.RunSync()

	start := time.Now()
	w.TriggerSync()
	asrt.Eventually(func() bool { return w.GetStatus().Idle }, 6*time.Second, 20*time.Millisecond)
	elapsed := time.Since(start)

	asrt.GreaterOrEqual(elapsed, 3*time.Second, "failed retries finished too early: %v", elapsed)
	asrt.LessOrEqual(elapsed, 5*time.Second, "failed retries took too long: %v", elapsed)
	asrt.False(w.GetStatus().Result)
	asrt.Equal(4, int(atomic.LoadInt32(&d.RunCnt)))
}

// successExecutor succeeds on the n-th invocation.
type successExecutor struct {
	RunCnt  int32
	success int32
}

func (s *successExecutor) RunOnce(logger *logrus.Entry, utilities []utility) (execResult, error) {
	n := atomic.AddInt32(&s.RunCnt, 1)
	if n < s.success {
		return execResult{"", "boom"}, errors.New("not yet")
	}
	return execResult{"ok", ""}, nil
}

func TestExecutorInvokeWorkerSuccessUpdatesLastFinished(t *testing.T) {
	asrt := assert.New(t)
	e := &successExecutor{success: 2}
	cfg := config.RepoConfig{
		"retry_interval": 0,
		"retry":          2,
		"name":           "ok",
	}
	before := time.Now().Add(-time.Hour)
	w, err := NewExecutorInvokeWorker(e, Status{Idle: true, Result: false, LastFinished: before}, cfg, make(chan int, 1))
	asrt.Nil(err)
	go w.RunSync()
	w.TriggerSync()
	asrt.Eventually(func() bool { return w.GetStatus().Idle && atomic.LoadInt32(&e.RunCnt) >= 2 },
		2*time.Second, 10*time.Millisecond)
	st := w.GetStatus()
	asrt.True(st.Result)
	asrt.True(st.LastFinished.After(before), "success should refresh last finished")
}

type limitReader struct {
	cnt   int
	limit int
}

func newLimitReader(limit int) *limitReader {
	return &limitReader{
		cnt:   0,
		limit: limit,
	}
}
func (i *limitReader) Read(p []byte) (int, error) {
	if i.cnt > i.limit {
		return 0, io.EOF
	}
	i.cnt += len(p)
	for i := 0; i < len(p); i++ {
		p[i] = 5 // shouldn't use zero here, because sometimes pages filled with zero are not allocated
	}
	return len(p), nil
}

func TestUtilityRlimit(t *testing.T) {
	asrt := assert.New(t)
	external_worker, ok := NewExternalWorker(config.RepoConfig{
		"name":       "test_worker",
		"rlimit_mem": "10M",
	})
	asrt.Nil(ok)

	rlimitUtility := newRlimit(external_worker)

	cmd := exec.Command("rev")
	cmd.Stdin = newLimitReader(20000000) // > 10M = 10485760
	rlimitUtility.preHook()
	err1 := cmd.Start()
	rlimitUtility.postHook()
	var err2 error
	if err1 == nil {
		err2 = cmd.Wait()
	}
	asrt.True(err1 != nil || err2 != nil)
}

func TestShellScriptWorkerArgParse(t *testing.T) {
	c := map[string]interface{}{
		"type":   "shell_script",
		"name":   "shell",
		"script": "wc -l /proc/stat",
	}
	w, err := NewWorker(c, time.Now(), true)

	asrt := assert.New(t)
	asrt.Nil(err)

	go w.RunSync()
	// workarounds
	time.Sleep(time.Millisecond * 500)
	w.TriggerSync()
	time.Sleep(time.Millisecond * 500)
	for !w.GetStatus().Idle {
		time.Sleep(time.Millisecond * 500)
	}
	asrt.True(w.GetStatus().Idle)
	asrt.True(w.GetStatus().Result)
}
