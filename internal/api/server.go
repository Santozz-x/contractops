// Package api is the HTTP surface of ContractOps. It authenticates clients,
// validates requests with the same rules the worker applies later, and turns
// them into RECEIVED operations. It cannot sign or send anything: this
// package and cmd/api do not import the signer, builder, simulator, submitter
// or executor (checked by TestAPIBinaryHasNoSigningCode).
package api

import (
	"context"
	_ "embed"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution/intake"
	"contractops/internal/storage"
)

//go:embed openapi.json
var openAPIDocument []byte

// BasePath is the prefix of every route.
const BasePath = "/api/v1"

// Deps are the collaborators of the API.
type Deps struct {
	UoW      storage.UnitOfWork
	Registry registry.Registry
	Intake   *intake.Service
	Clients  *ClientStore
	Clock    clock.Clock
	Log      *slog.Logger
	// Network is the only network this deployment serves (default for requests).
	Network string
	// Ping checks the database. nil = always healthy (tests).
	Ping func(ctx context.Context) error
	// Version is reported by /health.
	Version string
}

// Server is the HTTP API.
type Server struct {
	d       Deps
	engine  *gin.Engine
	limiter *limiter
}

// New builds the router.
func New(d Deps) (*Server, error) {
	if d.UoW == nil || d.Registry == nil || d.Intake == nil || d.Clients == nil || d.Clock == nil || d.Network == "" {
		return nil, errors.New("api: unit of work, registry, intake, clients, clock and network are required")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	gin.SetMode(gin.ReleaseMode)
	e := gin.New()
	e.HandleMethodNotAllowed = true
	e.RedirectTrailingSlash = false
	e.RedirectFixedPath = false
	if err := e.SetTrustedProxies(nil); err != nil { // never trust X-Forwarded-For: the client address is the socket's
		return nil, err
	}
	s := &Server{d: d, engine: e, limiter: newLimiter(d.Clock)}

	e.Use(s.recovery(), s.correlation(), s.securityHeaders(), s.accessLog())
	e.NoRoute(func(c *gin.Context) { s.fail(c, http.StatusNotFound, "not_found", "no such route") })
	e.NoMethod(func(c *gin.Context) {
		s.fail(c, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed on this route")
	})

	v1 := e.Group(BasePath)
	v1.GET("/health", s.health)
	v1.GET("/openapi.json", s.openAPI)

	auth := v1.Group("", s.authenticate())
	auth.GET("/contracts", s.listContracts)
	auth.GET("/contracts/:name", s.getContract)
	auth.GET("/contracts/:name/versions", s.contractVersions)
	auth.POST("/operations", s.createOperation)
	auth.GET("/operations", s.listOperations)
	auth.GET("/operations/:id", s.getOperation)
	auth.GET("/operations/:id/events", s.operationEvents)
	auth.GET("/transactions/:hash", s.getTransaction)
	auth.GET("/system/deployments", s.systemDeployments)
	auth.GET("/system/status", s.systemStatus)
	return s, nil
}

// Handler returns the http.Handler to serve.
func (s *Server) Handler() http.Handler { return s.engine }

// Route is a registered method and path.
type Route struct{ Method, Path string }

// Routes lists every registered route (used to keep the OpenAPI document honest).
func (s *Server) Routes() []Route {
	var out []Route
	for _, r := range s.engine.Routes() {
		out = append(out, Route{Method: r.Method, Path: r.Path})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Method < out[j].Method
	})
	return out
}

// HTTPServer returns an http.Server with the configured timeouts.
func (s *Server) HTTPServer(addr string, readHeader, read, write time.Duration) *http.Server {
	return &http.Server{
		Addr: addr, Handler: s.engine,
		ReadHeaderTimeout: readHeader, ReadTimeout: read, WriteTimeout: write,
		MaxHeaderBytes: 16 << 10,
	}
}

func (s *Server) openAPI(c *gin.Context) {
	c.Data(http.StatusOK, "application/json; charset=utf-8", openAPIDocument)
}
