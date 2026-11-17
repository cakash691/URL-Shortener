package urls

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/cakash691/url-shortener/internal/httpx"
)

// maxBodyBytes caps request bodies: plenty for a 2048-character URL.
const maxBodyBytes = 8 << 10 // 8 KiB

// Handler exposes the Service over HTTP.
type Handler struct {
	svc     *Service
	baseURL string // e.g. "http://localhost:8080", used to build short_url
	log     *slog.Logger
}

// NewHandler returns a Handler. baseURL must not end with a slash.
func NewHandler(svc *Service, baseURL string, log *slog.Logger) *Handler {
	return &Handler{svc: svc, baseURL: baseURL, log: log}
}

// Register adds the routes to mux. Go's router always picks the most
// specific matching pattern, so a literal route like GET /healthz wins
// over GET /{key} regardless of registration order.
//
// limit, if not nil, wraps the shorten endpoint, typically with rate
// limiting. It's the only route that writes to the database, so it's the
// one worth protecting from floods.
func (h *Handler) Register(mux *http.ServeMux, limit func(http.Handler) http.Handler) {
	var shorten http.Handler = http.HandlerFunc(h.shorten)
	if limit != nil {
		shorten = limit(shorten)
	}
	mux.Handle("POST /api/v1/urls", shorten)
	mux.HandleFunc("GET /api/v1/urls/{key}", h.lookup)
	mux.HandleFunc("GET /{key}", h.redirect)
}

type shortenRequest struct {
	LongURL string `json:"long_url"`
}

type urlResponse struct {
	Key       string    `json:"key"`
	ShortURL  string    `json:"short_url"`
	LongURL   string    `json:"long_url"`
	CreatedAt time.Time `json:"created_at"`
}

// shorten handles POST /api/v1/urls. It answers 201 Created for a new link
// and 200 OK when the URL had already been shortened.
func (h *Handler) shorten(w http.ResponseWriter, r *http.Request) {
	var req shortenRequest
	if err := httpx.DecodeJSON(w, r, &req, maxBodyBytes); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body must be at most 8 KiB")
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, "invalid_json",
			`request body must be JSON like {"long_url": "https://example.com"}: `+err.Error())
		return
	}

	u, created, err := h.svc.Shorten(r.Context(), req.LongURL)
	var verr *ValidationError
	switch {
	case errors.As(err, &verr):
		httpx.WriteError(w, http.StatusBadRequest, "invalid_url", verr.Message)
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/api/v1/urls/"+u.Key)
	}
	httpx.WriteJSON(w, status, h.response(u))
}

// redirect handles GET /{key}: the hot path every click goes through.
func (h *Handler) redirect(w http.ResponseWriter, r *http.Request) {
	u, ok := h.resolve(w, r)
	if !ok {
		return
	}
	// 302, not 301: browsers cache a 301 indefinitely and stop asking us,
	// which would rule out counting clicks later and leaves stale redirects
	// behind whenever the database is reset during development.
	w.Header().Set("Cache-Control", "private, max-age=0")
	http.Redirect(w, r, u.LongURL, http.StatusFound)
}

// lookup handles GET /api/v1/urls/{key}: the link's details as JSON,
// without redirecting.
func (h *Handler) lookup(w http.ResponseWriter, r *http.Request) {
	u, ok := h.resolve(w, r)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h.response(u))
}

// resolve looks up the {key} path value, reports in the X-Cache header where
// the answer came from (HIT, MISS or BYPASS), and writes the error response
// itself when the lookup fails.
func (h *Handler) resolve(w http.ResponseWriter, r *http.Request) (URL, bool) {
	u, status, err := h.svc.Resolve(r.Context(), r.PathValue("key"))
	if status != "" {
		w.Header().Set("X-Cache", string(status))
	}
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, "not_found", "short link not found")
		return URL{}, false
	case errors.Is(err, context.Canceled):
		return URL{}, false // the client went away; there's no one to answer
	case err != nil:
		h.internalError(w, r, err)
		return URL{}, false
	}
	return u, true
}

func (h *Handler) internalError(w http.ResponseWriter, r *http.Request, err error) {
	h.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	httpx.WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
}

func (h *Handler) response(u URL) urlResponse {
	return urlResponse{
		Key:       u.Key,
		ShortURL:  h.baseURL + "/" + u.Key,
		LongURL:   u.LongURL,
		CreatedAt: u.CreatedAt.UTC(),
	}
}
