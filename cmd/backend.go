package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/kossiitkgp/kwoc-backend/v2/server"
	"github.com/kossiitkgp/kwoc-backend/v2/utils"

	"github.com/joho/godotenv"
	"github.com/rs/cors"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gorm.io/plugin/prometheus"
)

// shutdownTimeout bounds how long the server waits for in-flight requests to
// finish after receiving a termination signal. The process must exit within
// five seconds.
const shutdownTimeout = 5 * time.Second

// main function
//
//	@title						KWoC Backend
//	@version					2.0.0
//	@description				KWoC Backend API written in go
//	@securityDefinitions.apikey	JWT
//	@in							Header
//	@name						Bearer
//	@description				Must include the Bearer key in the header with the JWT string for login.
//	@BasePath					/
func main() {
	// Parse command-line arguments
	envFile := flag.String("envFile", ".env", "A file to load environment variables from.")
	flag.Parse()

	// Logger options ( using zerrolog )
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr})

	// Load environment variables via .env files
	log.Info().Msgf("Attempting to load environment variables from %s.", *envFile)
	dotenv_err := godotenv.Load(*envFile)

	if dotenv_err != nil {
		log.Warn().Msgf("Failed to load environment variables from %s", *envFile)
	} else {
		log.Info().Msgf("Successfully loaded environment variables from %s", *envFile)
	}

	db, db_err := utils.GetDB()

	if db_err != nil {
		log.Fatal().Err(db_err).Msg("Error connecting to the database.")
	}

	mig_err := utils.MigrateModels(db)
	if mig_err != nil {
		log.Fatal().Err(mig_err).Msg("Database migration error.")
	}

	// Initialize GORM Prometheus plugin
	if err := db.Use(prometheus.New(prometheus.Config{
		DBName:          "kwoc_backend", // using DBName as metrics label
		RefreshInterval: 15,
		PushAddr:        "", // push metrics if necessary
		StartServer:     false,
		HTTPServerPort:  8080, // port for separate server (unused)
		MetricsCollector: []prometheus.MetricsCollector{
			&prometheus.Postgres{
				VariableNames: []string{"Threads_running"},
			},
		},
	})); err != nil {
		log.Error().Err(err).Msg("Failed to register GORM Prometheus plugin")
	}

	log.Info().Msg("Creating mux router")
	router := server.NewRouter(db, false)

	port := os.Getenv("BACKEND_PORT")
	if port == "" {
		port = "8080"
	}

	// Sanity check for backend port
	_, err := strconv.Atoi(port)
	if err != nil {
		log.Fatal().Err(err).Msg("BACKEND_PORT env variable is invalid")
		os.Exit(1)
	}

	corsObj := cors.New(cors.Options{
		AllowedOrigins:   []string{os.Getenv("ORIGINS_ALLOWED")},
		AllowCredentials: true,
		AllowedHeaders:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE"},
	})

	// http.Server with explicit timeouts. Shutdown is driven through the
	// server's Shutdown method below rather than os.Exit, so the listener stops
	// accepting new connections while in-flight requests are allowed to finish.
	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           corsObj.Handler(router),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Intercept SIGINT (Ctrl-C) and SIGTERM (container orchestrator stop).
	// A buffered channel of size 1 is required by signal.Notify.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	// Run the listener in a goroutine so the main goroutine can wait on the
	// termination signal.
	serverErrChan := make(chan error, 1)
	go func() {
		log.Info().Msg("Starting server on port : " + port)
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serverErrChan <- serveErr
		}
		close(serverErrChan)
	}()

	select {
	case serveErr := <-serverErrChan:
		if serveErr != nil {
			log.Fatal().Err(serveErr).Msg("Error starting the server.")
		}
	case sig := <-sigChan:
		log.Info().Msgf("Received %s, shutting down server", sig)

		// Stop accepting new requests immediately and wait for in-flight
		// requests to complete, bounded by the five-second deadline.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		if shutdownErr := httpServer.Shutdown(shutdownCtx); shutdownErr != nil {
			log.Err(shutdownErr).Msg("Graceful shutdown timed out; forcing exit.")
		}

		if sqlDB, poolErr := db.DB(); poolErr == nil {
			_ = sqlDB.Close()
		}

		log.Info().Msg("Server shut down cleanly.")
	}
}
