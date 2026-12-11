package server

import (
	"context"
	"fmt"

	"github.com/telepace/voiceflow/internal/storage"
	"github.com/telepace/voiceflow/internal/stt"
	"github.com/telepace/voiceflow/internal/tts"
)

// services 是单个 Server 快照使用的服务集合，便于测试注入。
type services struct {
	stt     stt.Service
	tts     tts.Service
	storage storage.Service
}

// audioTaskRunner 负责在会话结束后执行“存储 + 转写 + 推送结果”。
//
// 设计要点：
//   - 每个结束会话只有一个 runner 任务（由 SessionManager 的原子 detach 保证）；
//   - 任务受 ctx 控制，ctx 取消后（连接断开/关停超时）立即停止并放弃写消息；
//   - 并发数受信号量约束，防止大量会话同时结束时内存/连接数失控；
//   - 任务计入 Server 的在途任务计数，关停时可以等待其收敛。
type audioTaskRunner struct {
	limiter chan struct{}
}

func newAudioTaskRunner(maxConcurrent int) *audioTaskRunner {
	if maxConcurrent <= 0 {
		maxConcurrent = 64
	}
	return &audioTaskRunner{
		limiter: make(chan struct{}, maxConcurrent),
	}
}

// run 执行一个会话的收尾流程。
func (r *audioTaskRunner) run(ctx context.Context, svc services, conn *connection, sessionID string, audio []byte, oneShot bool) {
	if len(audio) == 0 {
		// 没有任何音频时也返回确定的结果，保证客户端一定收到完成事件。
		conn.sendJSONFromTask(ctx, map[string]interface{}{
			"type":       "audio_stored",
			"session_id": sessionID,
			"audio_url":  "",
		})
		conn.sendJSONFromTask(ctx, map[string]interface{}{
			"type":       "recognition_complete",
			"session_id": sessionID,
			"text":       "",
		})
		if oneShot {
			conn.close()
		}
		return
	}

	select {
	case r.limiter <- struct{}{}:
		defer func() { <-r.limiter }()
	case <-ctx.Done():
		return
	}

	audioURL, storeErr := storeWithContext(ctx, svc.storage, audio)
	if ctx.Err() != nil {
		return // 已取消：放弃写消息
	}
	if storeErr != nil {
		conn.sendJSONFromTask(ctx, map[string]interface{}{
			"type":       "storage_error",
			"session_id": sessionID,
			"error":      storeErr.Error(),
		})
	} else {
		conn.sendJSONFromTask(ctx, map[string]interface{}{
			"type":       "audio_stored",
			"session_id": sessionID,
			"audio_url":  audioURL,
		})
	}

	text, recErr := recognizeWithContext(ctx, svc.stt, audio, audioURL)
	if ctx.Err() != nil {
		return
	}
	if recErr != nil {
		conn.sendJSONFromTask(ctx, map[string]interface{}{
			"type":       "recognition_error",
			"session_id": sessionID,
			"error":      recErr.Error(),
		})
		return
	}

	conn.sendJSONFromTask(ctx, map[string]interface{}{
		"type":       "recognition_complete",
		"session_id": sessionID,
		"text":       text,
	})

	if oneShot {
		conn.close()
	}
}

// storeWithContext 调用存储服务。存储接口不接受 context，这里用 goroutine + select
// 让取消能及时生效；被放弃的调用结果被丢弃，不会写回任何连接。
func storeWithContext(ctx context.Context, svc storage.Service, audio []byte) (string, error) {
	if svc == nil {
		return "", fmt.Errorf("storage service not configured")
	}

	type result struct {
		url string
		err error
	}
	done := make(chan result, 1)
	go func() {
		var url string
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("storage panic: %v", rec)
			}
			done <- result{url: url, err: err}
		}()
		url, err = svc.StoreAudio(audio)
	}()

	select {
	case res := <-done:
		return res.url, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// recognizeWithContext 调用 STT 服务，语义与 storeWithContext 相同。
func recognizeWithContext(ctx context.Context, svc stt.Service, audio []byte, audioURL string) (string, error) {
	if svc == nil {
		return "", fmt.Errorf("stt service not configured")
	}

	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		var text string
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("stt panic: %v", rec)
			}
			done <- result{text: text, err: err}
		}()
		text, err = svc.Recognize(audio, audioURL)
	}()

	select {
	case res := <-done:
		return res.text, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// synthesizeWithContext 供文本消息使用，同样受 ctx 保护。
func synthesizeWithContext(ctx context.Context, svc tts.Service, text string) ([]byte, error) {
	if svc == nil {
		return nil, fmt.Errorf("tts service not configured")
	}

	type result struct {
		audio []byte
		err   error
	}
	done := make(chan result, 1)
	go func() {
		var audio []byte
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("tts panic: %v", rec)
			}
			done <- result{audio: audio, err: err}
		}()
		audio, err = svc.Synthesize(text)
	}()

	select {
	case res := <-done:
		return res.audio, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
