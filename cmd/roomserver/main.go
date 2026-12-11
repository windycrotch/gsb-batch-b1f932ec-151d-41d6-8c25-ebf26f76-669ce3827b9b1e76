// Command roomserver runs a real Fab.io game-room service backed by the actor
// model. It wires the production RoomGateway (socket.io connections) to
// actors.RoomManager (one serial room actor per room) and exposes the
// lifecycle guarantees implemented in the actors and controllers packages:
//
//   - stable player identity with connection-generation fencing
//   - immediate membership/online-count removal on disconnect
//   - ordered room close: reject new events -> drain queued events -> release
//
// Run:
//
//	go run ./cmd/roomserver -addr :8080
//
// Then use the Go demo client:
//
//	go run ./cmd/roomclient -scenario reconnect
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kooinam/fab.io/actors"
	"github.com/kooinam/fab.io/controllers"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	nsp := flag.String("nsp", "/game", "socket.io namespace")
	flag.Parse()

	controllerManager := &controllers.Manager{}
	controllerManager.Setup(nil)

	actorManager := &actors.Manager{}
	actorManager.Setup(nil)

	roomManager := actors.NewRoomManager(actorManager)
	gateway := controllers.NewRoomGateway(controllerManager, roomManager, *nsp)
	gateway.Register()

	controllerManager.StartServeLoop()

	mux := http.NewServeMux()
	mux.Handle("/socket.io/", controllerManager.SocketServer())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("fab.io room server\n"))
	})

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serverErr := make(chan error, 1)

	go func() {
		log.Printf("roomserver listening on http://127.0.0.1%s (socket.io nsp=%s)", *addr, *nsp)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-serverErr:
		log.Fatalf("http server: %v", err)
	case sig := <-stop:
		log.Printf("received %v, shutting down rooms (drain -> release)...", sig)
	}

	// Ordered shutdown of every room: gate closes, queued events drain,
	// actors and their goroutines are released.
	roomManager.CloseAll(10 * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(ctx); err != nil {
		log.Printf("http shutdown: %v", err)
	}

	_ = controllerManager.Close()
	actorManager.Close()

	log.Printf("roomserver stopped")
}
