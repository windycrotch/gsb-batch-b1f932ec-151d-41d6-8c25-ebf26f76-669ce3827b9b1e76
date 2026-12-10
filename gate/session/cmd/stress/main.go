// Command stress 是网关会话接管验收的可重复压测入口：
//
//	go run ./gate/session/cmd/stress
//	go run ./gate/session/cmd/stress -accounts=200 -cycles=25 -rounds=3
//
// 它对 session.Manager 状态机执行 200 并发账号、连续 3 轮的登录/重连
// 接管压测，打印每轮 P50/P95/P99，并在 P95>300ms 或 P99>800ms、
// 状态不一致时以非零码退出。真实 websocket 链路的端到端压测见
// gate 包的 TestSessionAcceptanceWSStress（需在保留完整 GOPATH
// 依赖的环境中运行，参考 gate/session/ACCEPTANCE.md）。
package main

import (
	"flag"
	"fmt"
	"os"

	"gohappy/gate/session"
)

func main() {
	cfg := session.DefaultStressConfig()
	flag.IntVar(&cfg.Accounts, "accounts", cfg.Accounts, "并发账号（连接）数")
	flag.IntVar(&cfg.Cycles, "cycles", cfg.Cycles, "每账号每轮接管循环数")
	flag.IntVar(&cfg.Rounds, "rounds", cfg.Rounds, "连续压测轮数")
	flag.DurationVar(&cfg.TTL, "ttl", cfg.TTL, "离线缓存 TTL")
	flag.IntVar(&cfg.ReconnectEvery, "reconnect-every", cfg.ReconnectEvery, "每 N 个循环插入断线重连（0 关闭）")
	flag.Parse()

	fmt.Printf("session takeover stress: accounts=%d cycles=%d rounds=%d\n",
		cfg.Accounts, cfg.Cycles, cfg.Rounds)
	rep := session.RunStress(cfg)
	fmt.Print(rep.String())
	if rep.AllPass() {
		fmt.Println("ACCEPTANCE PASS: all rounds within P95<=300ms P99<=800ms and state consistent")
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, "ACCEPTANCE FAIL: see violations above")
	os.Exit(1)
}
