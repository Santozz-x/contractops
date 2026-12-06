package api

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	ctxCID    = "contractops.correlation_id"
	ctxClient = "contractops.client"
	// HeaderCorrelation is accepted from clients and always returned.
	HeaderCorrelation = "X-Correlation-Id"
)

var cidShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,63}$`)

func newCID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func cidOf(c *gin.Context) string { v, _ := c.Get(ctxCID); s, _ := v.(string); return s }

func clientOf(c *gin.Context) *Client { v, _ := c.Get(ctxClient); cl, _ := v.(*Client); return cl }

// correlation reads or creates the correlation id. A client-supplied value is
// used only if it is a harmless token: it ends up in logs and in responses.
func (s *Server) correlation() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader(HeaderCorrelation)
		if !cidShape.MatchString(id) {
			id = newCID()
		}
		c.Set(ctxCID, id)
		c.Header(HeaderCorrelation, id)
		c.Next()
	}
}

func (s *Server) securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		c.Next()
	}
}

// accessLog records one line per request. It logs the route template, never
// the query string, headers or body: those can carry tokens and arguments.
func (s *Server) accessLog() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := s.d.Clock.Now()
		c.Next()
		route := c.FullPath()
		if route == "" {
			route = "(unmatched)"
		}
		principal := ""
		if cl := clientOf(c); cl != nil {
			principal = cl.ID
		}
		s.d.Log.Info("http_request",
			"method", c.Request.Method, "route", route, "status", c.Writer.Status(),
			"duration_ms", s.d.Clock.Now().Sub(start).Milliseconds(), "bytes", c.Writer.Size(),
			"correlation_id", cidOf(c), "principal", principal)
	}
}

// recovery turns a panic into a uniform 500. The panic value is logged without
// request data and never sent to the client.
func (s *Server) recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if p := recover(); p != nil {
				s.d.Log.Error("panic in handler", "correlation_id", cidOf(c), "route", c.FullPath(), "panic", sanitizePanic(p))
				if !c.Writer.Written() {
					s.fail(c, http.StatusInternalServerError, "internal", "internal error")
				}
				c.Abort()
			}
		}()
		c.Next()
	}
}

func sanitizePanic(p any) string {
	if e, ok := p.(error); ok {
		return truncate(e.Error(), 200)
	}
	if s, ok := p.(string); ok {
		return truncate(s, 200)
	}
	return "non-error panic"
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// authenticate checks the bearer token, then the client's rate limit.
func (s *Server) authenticate() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := remoteIP(c.Request.RemoteAddr)
		token, ok := bearer(c.GetHeader("Authorization"))
		var cl *Client
		if ok {
			cl, ok = s.d.Clients.Authenticate(token)
		}
		if !ok {
			// Failed attempts are rationed per address so a token cannot be guessed at wire speed.
			if allowed, wait := s.limiter.allow("fail:"+ip, 20, 10); !allowed {
				s.tooMany(c, wait)
				return
			}
			c.Header("WWW-Authenticate", `Bearer realm="contractops"`)
			s.fail(c, http.StatusUnauthorized, "unauthorized", "a valid bearer token is required")
			return
		}
		if allowed, wait := s.limiter.allow("client:"+cl.ID, cl.RatePerMinute, cl.Burst); !allowed {
			s.tooMany(c, wait)
			return
		}
		c.Set(ctxClient, cl)
		c.Next()
	}
}

func (s *Server) tooMany(c *gin.Context, wait time.Duration) {
	secs := int((wait + time.Second - 1) / time.Second)
	c.Header("Retry-After", strconv.Itoa(secs))
	s.fail(c, http.StatusTooManyRequests, "rate_limited", "too many requests; retry after "+strconv.Itoa(secs)+"s")
}

// bearer extracts the token of an "Authorization: Bearer <token>" header.
func bearer(h string) (string, bool) {
	const p = "bearer "
	if len(h) <= len(p) || !strings.EqualFold(h[:len(p)], p) {
		return "", false
	}
	t := strings.TrimSpace(h[len(p):])
	return t, t != "" && !strings.ContainsAny(t, " \t")
}

func remoteIP(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}
