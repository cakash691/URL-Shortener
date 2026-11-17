package httpx

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
)

// Logger logs one line per request with its method, path, status and
// duration, plus the X-Cache result when the response has one.
func Logger(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration", time.Since(start).Round(time.Microsecond),
		}
		if c := rec.Header().Get("X-Cache"); c != "" {
			attrs = append(attrs, "cache", c)
		}
		log.Info("request", attrs...)
	})
}

// Recover turns a panic in a handler into a logged 500 response, instead
// of a dropped connection with no explanation.
func Recover(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler { // a deliberate abort; let net/http handle it
				panic(v)
			}
			log.Error("panic in handler", "path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
			WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		}()
		next.ServeHTTP(w, r)
	})
}

// statusRecorder remembers the status code a handler sent.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
