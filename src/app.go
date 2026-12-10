package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io/ioutil"
	"log"
	"net/http"
	"net/http/httputil"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

var _appInstance *App
var _appOnce sync.Once

func GetApp() *App {
	_appOnce.Do(func() {
		_appInstance = &App{}
	})
	return _appInstance
}

type App struct {
	PublicRouter              *mux.Router
	BackendRouter             *mux.Router
	Proxy                     *httputil.ReverseProxy
	CleanRefreshTokensTicker  *time.Ticker
	CleanPendingActionsTicker *time.Ticker
}

func (a *App) InitializePublicRouter() {
	a.InitializeProxy()
	a.PublicRouter = mux.NewRouter()
	routers := make(map[string]Route)
	routers[GetConfig().PublicAPIPath] = &AuthRouter{}
	for route, router := range routers {
		subRouter := a.PublicRouter.PathPrefix(route).Subrouter()
		router.setupRoutes(subRouter)
	}
	if GetConfig().EnableCors {
		a.PublicRouter.PathPrefix("/").Methods("OPTIONS").HandlerFunc(CorsHandler)
		a.PublicRouter.Use(CorsMiddleware)
	}
	a.PublicRouter.PathPrefix("/").HandlerFunc(ProxyHandler)
	a.PublicRouter.Use(VerifyJwtMiddleware)
}

func (a *App) InitializeBackendRouter() {
	a.BackendRouter = mux.NewRouter()
	routers := make(map[string]Route)
	routers["/users/"] = &UserRouter{}
	for route, router := range routers {
		subRouter := a.BackendRouter.PathPrefix(route).Subrouter()
		router.setupRoutes(subRouter)
	}
}

func (a *App) InitializeProxy() {
	target := GetConfig().ProxyTarget
	targetQuery := target.RawQuery
	director := func(req *http.Request) {
		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		req.URL.Path = a._SingleJoiningSlash(target.Path, req.URL.Path)
		if targetQuery == "" || req.URL.RawQuery == "" {
			req.URL.RawQuery = targetQuery + req.URL.RawQuery
		} else {
			req.URL.RawQuery = targetQuery + "&" + req.URL.RawQuery
		}
		if _, ok := req.Header["User-Agent"]; !ok {
			// explicitly disable User-Agent so it's not set to default value
			req.Header.Set("User-Agent", "")
		}
	}
	a.Proxy = &httputil.ReverseProxy{Director: director}
}

func (a *App) InitializeTimers() {
	a.CleanRefreshTokensTicker = time.NewTicker(time.Hour * 1)
	go func() {
		for {
			select {
			case <-a.CleanRefreshTokensTicker.C:
				log.Println("Cleaning up expired refresh tokens...")
				GetRefreshTokenRepository().CleanUp()
			}
		}
	}()
	a.CleanPendingActionsTicker = time.NewTicker(time.Hour * 1)
	go func() {
		for {
			select {
			case <-a.CleanPendingActionsTicker.C:
				log.Println("Cleaning up expired pending actions...")
				GetPendingActionRepository().CleanUp()
			}
		}
	}()
}

func (a *App) GenerateBackendCert() {
	log.Println("Generating Backend mTLS Certificate...")
	dir := GetConfig().BackendCertDir
	ca, err := CertCreateCA()
	if err != nil {
		log.Fatalln(err)
	}
	if err := ca.SavePrivateKey(dir + "ca.key"); err != nil {
		log.Fatalln(err)
	}
	if err := ca.SaveCertificate(dir + "ca.crt"); err != nil {
		log.Fatalln(err)
	}

	server, err := CertCreateSign(ca)
	if err != nil {
		log.Fatalln(err)
	}
	if err := server.SavePrivateKey(dir + "server.key"); err != nil {
		log.Fatalln(err)
	}
	if err := server.SaveCertificate(dir + "server.crt"); err != nil {
		log.Fatalln(err)
	}

	client, err := CertCreateSign(ca)
	if err != nil {
		log.Fatalln(err)
	}
	if err := client.SavePrivateKey(dir + "client.key"); err != nil {
		log.Fatalln(err)
	}
	if err := client.SaveCertificate(dir + "client.crt"); err != nil {
		log.Fatalln(err)
	}
}

func (a *App) Run(publicListenAddr, backendListenAddr string) {
	if GetConfig().BackendGenerateCert {
		a.GenerateBackendCert()
	}
	log.Println("Initializing REST services...")
	publicServer := &http.Server{
		Addr:              publicListenAddr,
		WriteTimeout:      time.Second * 15,
		ReadTimeout:       time.Second * 15,
		ReadHeaderTimeout: time.Second * 10,
		IdleTimeout:       time.Second * 60,
		Handler:           a.PublicRouter,
	}
	publicErr := make(chan error, 1)
	go func() {
		if err := publicServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			publicErr <- err
			return
		}
		publicErr <- nil
	}()
	log.Println("Public HTTP Server listening on", publicListenAddr)
	tlsConfig := a._CreateTLSConfig()
	backendServer := &http.Server{
		Addr:              backendListenAddr,
		WriteTimeout:      time.Second * 15,
		ReadTimeout:       time.Second * 15,
		ReadHeaderTimeout: time.Second * 10,
		IdleTimeout:       time.Second * 60,
		Handler:           a.BackendRouter,
		TLSConfig:         tlsConfig,
	}
	backendErr := make(chan error, 1)
	go func() {
		if err := backendServer.ListenAndServeTLS(GetConfig().BackendCertDir+"server.crt", GetConfig().BackendCertDir+"server.key"); err != nil && err != http.ErrServerClosed {
			backendErr <- err
			return
		}
		backendErr <- nil
	}()
	log.Println("Backend HTTPS Server listening on", backendListenAddr)
	c := make(chan os.Signal, 2)
	// React to Ctrl+C, container/systemd termination and (on Windows) a
	// CTRL_BREAK_EVENT so harnesses can request a graceful drain.
	sigs := append([]os.Signal{os.Interrupt}, platformSignals()...)
	signal.Notify(c, sigs...)
	select {
	case sig := <-c:
		log.Println("Received signal", sig, "- shutting down...")
	case err := <-publicErr:
		if err != nil {
			log.Println("Public server failed:", err)
		}
	case err := <-backendErr:
		if err != nil {
			log.Println("Backend server failed:", err)
		}
	}
	// Stop background cleanup work first so no new writes happen during drain.
	if a.CleanPendingActionsTicker != nil {
		a.CleanPendingActionsTicker.Stop()
	}
	if a.CleanRefreshTokensTicker != nil {
		a.CleanRefreshTokensTicker.Stop()
	}
	// Stop accepting new connections immediately, then wait for in-flight
	// requests to finish. The hard 12s limit stays inside the required 15s.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second*12)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := publicServer.Shutdown(shutdownCtx); err != nil {
			log.Println("Public server shutdown:", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := backendServer.Shutdown(shutdownCtx); err != nil {
			log.Println("Backend server shutdown:", err)
		}
	}()
	wg.Wait()
	// Force-close anything still hanging on so the process can exit.
	publicServer.Close()
	backendServer.Close()
	log.Println("Shutdown complete.")
}

func (a *App) _CreateTLSConfig() *tls.Config {
	crt, _ := filepath.Abs(GetConfig().BackendCertDir + "ca.crt")
	clientCaCert, err := ioutil.ReadFile(crt)
	if err != nil {
		log.Fatal(err)
	}
	caCertPool := x509.NewCertPool()
	caCertPool.AppendCertsFromPEM(clientCaCert)
	tlsConfig := &tls.Config{
		ClientCAs:                caCertPool,
		ClientAuth:               tls.RequireAndVerifyClientCert,
		PreferServerCipherSuites: true,
		MinVersion:               tls.VersionTLS12,
	}
	tlsConfig.BuildNameToCertificate()
	return tlsConfig
}

func (app *App) _SingleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}
