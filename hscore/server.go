package hscore

import (
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/gorilla/mux"
	"github.com/hexis-revival/hexagon/common"
)

type ScoreServer struct {
	Host   string
	Port   int
	Logger *common.Logger
	State  *common.State
	Locks  *KeyedLocks
}

type Context struct {
	Response http.ResponseWriter
	Request  *http.Request
	Server   *ScoreServer
}

func (server *ScoreServer) Serve() {
	bind := fmt.Sprintf("%s:%d", server.Host, server.Port)
	server.Logger.Infof("Listening on %s", bind)

	httpServer := &http.Server{
		Addr:              bind,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		server.Logger.Errorf("HTTP server error: %s", err)
	}
}

// Handler builds the real HTTP routing stack used by both the listening server
// and in-process integration tests (httptest).
func (server *ScoreServer) Handler() http.Handler {
	r := mux.NewRouter()
	r.HandleFunc("/web/bss-gentid.php", server.contextMiddleware(BeatmapGenTopicHandler)).Methods("POST")
	r.HandleFunc("/web/bss-upload.php", server.contextMiddleware(BeatmapUploadHandler)).Methods("POST")
	r.HandleFunc("/web/bss-genid.php", server.contextMiddleware(BeatmapGenIdHandler)).Methods("POST")
	r.HandleFunc("/web/bss-post.php", server.contextMiddleware(BeatmapPostHandler)).Methods("POST")
	r.HandleFunc("/web/hxs-bup.php", server.contextMiddleware(BeatmapUpdateHandler)).Methods("GET")
	r.HandleFunc("/score/submit", server.contextMiddleware(ScoreSubmissionHandler)).Methods("POST")
	r.HandleFunc("/a/{id}", server.contextMiddleware(AvatarHandler)).Methods("GET")

	return server.loggingMiddleware(r)
}

func NewServer(host string, port int, logger *common.Logger, state *common.State) *ScoreServer {
	return &ScoreServer{
		Host:   host,
		Port:   port,
		Logger: logger,
		State:  state,
		Locks:  NewKeyedLocks(),
	}
}

func (server *ScoreServer) contextMiddleware(handler func(*Context)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		context := &Context{
			Response: w,
			Request:  r,
			Server:   server,
		}

		w.Header().Set("Server", "Hexagon")

		// A panic in one submission request must never tear down the process
		// or leave the client with a bare connection reset: log the stack and
		// answer 500. The submission flow itself is transactional, so a panic
		// before/during its transactions leaves no half-committed state.
		defer func() {
			if recovered := recover(); recovered != nil {
				server.Logger.Errorf(
					"panic serving %s %s: %v\n%s",
					r.Method, r.URL.Path, recovered, debug.Stack(),
				)

				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("internal server error"))
			}
		}()

		handler(context)
	}
}

func (server *ScoreServer) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		time := time.Since(start)

		server.Logger.Infof(
			"%s - %s %s (%v)",
			r.RemoteAddr,
			r.Method,
			r.URL.Path,
			time,
		)
	})
}
