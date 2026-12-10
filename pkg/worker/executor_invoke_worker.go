package worker

import (
	"errors"
	"sync"
	"time"

	"github.com/davecgh/go-spew/spew"
	log "github.com/sirupsen/logrus"

	"github.com/sjtug/lug/pkg/config"
	"github.com/sjtug/lug/pkg/exporter"
	"github.com/sjtug/lug/pkg/helper"
)

const (
	// defaultRetry is the number of retries after the initial attempt.
	defaultRetry = 3
	// defaultRetryInterval is the delay between two attempts.
	defaultRetryInterval = 3 * time.Second
)

type executorInvokeWorker struct {
	executor       executor
	idle           bool
	result         bool
	retry          int
	retry_interval time.Duration
	lastFinished   time.Time
	stdout         *helper.MaxLengthStringSliceAdaptor
	stderr         *helper.MaxLengthStringSliceAdaptor
	cfg            config.RepoConfig
	name           string
	signal         chan int
	logger         *log.Entry
	rwmutex        sync.RWMutex
}

// creates a new executorInvokeWorker, which encapsules an executor
// into a Worker and provides functinalities like auto-retry and state
// management
func NewExecutorInvokeWorker(exector executor, status Status,
	cfg config.RepoConfig,
	signal chan int) (*executorInvokeWorker, error) {
	name, ok := cfg["name"].(string)
	if !ok {
		return nil, errors.New("No name in config")
	}
	w := &executorInvokeWorker{
		idle:           status.Idle,
		result:         status.Result,
		retry:          defaultRetry,
		retry_interval: defaultRetryInterval,
		lastFinished:   status.LastFinished,
		stdout:         helper.NewMaxLengthSlice(status.Stdout, 20),
		stderr:         helper.NewMaxLengthSlice(status.Stderr, 20),
		cfg:            cfg,
		signal:         signal,
		name:           name,
		logger:         log.WithField("worker", name),
		executor:       exector,
	}
	if retry_generic, ok := cfg["retry"]; ok {
		switch v := retry_generic.(type) {
		case int:
			w.retry = v
		case int64:
			w.retry = int(v)
		default:
			return nil, errors.New("retry should be an integer when present")
		}
		if w.retry < 0 {
			w.retry = 0
		}
	}

	if retry_interval_generic, ok := cfg["retry_interval"]; ok {
		var seconds int
		switch v := retry_interval_generic.(type) {
		case int:
			seconds = v
		case int64:
			seconds = int(v)
		default:
			return nil, errors.New("retry_interval should be an integer when present")
		}
		if seconds < 0 {
			seconds = 0
		}
		w.retry_interval = time.Duration(seconds) * time.Second
	}
	w.logger.Info(spew.Sprint(w))
	return w, nil
}

// TriggerSync marks the worker busy before handing the request to the sync
// loop. Marking it here (rather than inside RunSync) makes the "started"
// transition observable to callers as soon as TriggerSync returns, which the
// manager relies on to enforce its concurrency limit without races.
func (eiw *executorInvokeWorker) TriggerSync() {
	eiw.rwmutex.Lock()
	eiw.idle = false
	eiw.rwmutex.Unlock()
	eiw.signal <- 1
}

func (eiw *executorInvokeWorker) GetStatus() Status {
	eiw.rwmutex.RLock()
	defer eiw.rwmutex.RUnlock()
	return Status{
		Idle:         eiw.idle,
		Result:       eiw.result,
		LastFinished: eiw.lastFinished,
		Stdout:       eiw.stdout.GetAll(),
		Stderr:       eiw.stderr.GetAll(),
	}
}

func (eiw *executorInvokeWorker) GetConfig() config.RepoConfig {
	eiw.rwmutex.RLock()
	defer eiw.rwmutex.RUnlock()
	return eiw.cfg
}

func (w *executorInvokeWorker) RunSync() {
	for {
		w.logger.WithField("event", "start_wait_signal").Debug("start waiting for signal")
		<-w.signal
		w.logger.WithField("event", "signal_received").Debug("finished waiting for signal")
		w.logger.WithField("event", "start_execution").Info("start execution")

		// "retry" counts the additional attempts after the initial one, so a
		// total of retry+1 attempts are made. retry_interval is waited between
		// attempts only, never after the last one: once all attempts are
		// exhausted the worker must return to idle immediately.
		attempts := w.retry + 1
		var result execResult
		var err error
		for attempt := 1; attempt <= attempts; attempt++ {
			w.logger.WithField("event", "invoke_executor").WithField(
				"try_cnt", attempt).Debugf("Invoke executor for the %v time", attempt)
			utilities := []utility{newRlimit(w)}
			result, err = w.executor.RunOnce(w.logger, utilities)
			if err == nil {
				break
			}
			w.logger.WithField("event", "invoke_executor_fail").WithField(
				"try_cnt", attempt).Infof(
				"Failed on the %v-th executor. Error: %v", attempt, err.Error())
			w.logger.Debug("Stderr: ", result.Stderr)
			if attempt < attempts {
				time.Sleep(w.retry_interval)
			}
		}
		if err != nil {
			w.logger.WithField("event", "execution_fail").Error(err.Error())
			exporter.GetInstance().SyncFail(w.name)
			w.logger.Infof("Stderr: %s", result.Stderr)
			w.logger.Debugf("Stdout: %s", result.Stdout)
			w.rwmutex.Lock()
			w.result = false
			w.stdout.Put(result.Stdout)
			w.stderr.Put(result.Stderr)
			w.idle = true
			w.rwmutex.Unlock()
			continue
		}

		exporter.GetInstance().SyncSuccess(w.name)
		w.logger.WithField("event", "execution_succeed").Info("succeed")
		w.logger.Infof("Stderr: %s", result.Stderr)
		w.logger.Debugf("Stdout: %s", result.Stdout)
		w.rwmutex.Lock()
		w.stderr.Put(result.Stderr)
		w.stdout.Put(result.Stdout)
		w.result = true
		w.lastFinished = time.Now()
		w.idle = true
		w.rwmutex.Unlock()
	}
}
