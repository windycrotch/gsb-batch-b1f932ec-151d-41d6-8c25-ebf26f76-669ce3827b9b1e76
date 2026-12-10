// @title Game Server API
// @version 1.0
// @description Game lobby server with PostgreSQL, Redis, and WebSocket support
// @host localhost:8080
// @BasePath /
package main

import (
	"context"
	"log"

	"game-server/internal/config"
	"game-server/internal/database"
	redis2 "game-server/internal/redis"
	"game-server/internal/server"
	http2 "game-server/internal/server/api/http"
	"game-server/internal/server/api/ws"
	"game-server/internal/service"
	"game-server/internal/store"
)

func main() {
	cfg := config.Load()
	ctx := context.Background()

	var s store.Store

	pg, err := database.NewPostgres(ctx, cfg.PostgresDSN)
	if err != nil {
		// Degraded mode: keep the process alive with the in-memory store so
		// the realtime room/seat lifecycle and HTTP API remain fully usable
		// (e.g. local evaluation or environments without PostgreSQL). The
		// memory store implements the same atomic seat semantics as Postgres.
		log.Printf("Warning: PostgreSQL not available, falling back to in-memory store: %v", err)
		s = store.NewMemoryStore()
	} else {
		defer pg.Close()
		s = store.NewPostgresStore(pg)
	}

	rdb, err := redis2.NewClient(ctx, cfg.RedisAddr, cfg.RedisPass)
	if err != nil {
		log.Printf("Warning: Redis not available, real-time pub/sub disabled (local broadcast only): %v", err)
		rdb = nil
	}

	svcs := service.NewServices(s, rdb)

	hub := ws.NewHub()
	go hub.Run(ctx, rdb)

	handler := (&http2.Handler{
		Services: svcs,
		Hub:      hub,
	}).SetupHandler()

	server.StartServer(handler, cfg.ServerPort)
}
