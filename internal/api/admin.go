package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"folder-radio/internal/config"
)

//go:embed console/index.html console/console.css console/console.js
var console embed.FS

const adminAPI = "/api/admin/"

// Admin supplies only the explicit operator operations. The caller must bind
// to the validated loopback address and pass its canonical HTTP authority.
type Admin struct {
	Authority    string
	HTTPSOrigin  string // validated explicitly configured HTTPS origin, never inferred
	User         string
	Token        string
	OnAir        func() any
	Library      func(offset int, search string) any
	Queue        func() any
	Schedule     func() any
	History      func() any
	Settings     func() any
	SaveSettings func(config.SettingsPatch) error
	Skip         func() bool
	Rescan       func() bool
	// ReplaceQueue returns a public status code, never a filesystem error.
	ReplaceQueue func([]string) int
}

func WithAdmin(legacy http.Handler, a Admin) http.Handler {
	userHash, tokenHash := sha256.Sum256([]byte(a.User)), sha256.Sum256([]byte(a.Token))
	httpsAuthority := strings.TrimPrefix(a.HTTPSOrigin, "https://")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path != "/admin" && path != "/api/admin" && !strings.HasPrefix(path, "/admin/") && !strings.HasPrefix(path, adminAPI) {
			legacy.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		origin := ""
		if a.HTTPSOrigin != "" && r.Host == httpsAuthority {
			origin = a.HTTPSOrigin
		} else if a.Authority != "" && r.Host == a.Authority {
			origin = "http://" + a.Authority
		}
		if origin == "" {
			adminError(w, http.StatusForbidden, "invalid_host")
			return
		}
		user, token, parsed := r.BasicAuth()
		u, p := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(token))
		matches := subtle.ConstantTimeCompare(u[:], userHash[:]) & subtle.ConstantTimeCompare(p[:], tokenHash[:])
		if !parsed || a.Token == "" || matches != 1 || len(r.Header.Values("Authorization")) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Foldercast operator", charset="UTF-8"`)
			adminError(w, http.StatusUnauthorized, "authentication_required")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			origins := r.Header.Values("Origin")
			if len(origins) != 1 || origins[0] != origin {
				adminError(w, http.StatusForbidden, "invalid_origin")
				return
			}
		}
		serveAdmin(w, r, a)
	})
}

func serveAdmin(w http.ResponseWriter, r *http.Request, a Admin) {
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	var view func() any
	var file, contentType, allow string
	switch r.URL.Path {
	case "/admin", "/admin/":
		file, contentType = "index.html", "text/html; charset=utf-8"
	case "/admin/console.css":
		file, contentType = "console.css", "text/css; charset=utf-8"
	case "/admin/console.js":
		file, contentType = "console.js", "text/javascript; charset=utf-8"
	case adminAPI + "on-air":
		view = a.OnAir
	case adminAPI + "schedule":
		view = a.Schedule
	case adminAPI + "history":
		view = a.History
	case adminAPI + "settings":
		allow = "GET, HEAD, PATCH"
		if r.Method == http.MethodPatch {
			var patch config.SettingsPatch
			if !readAdminJSON(w, r, &patch) {
				return
			}
			if a.SaveSettings == nil {
				adminError(w, http.StatusServiceUnavailable, "settings_storage_unavailable")
				return
			}
			switch err := a.SaveSettings(patch); {
			case err == nil:
				adminJSON(w, http.StatusOK, a.Settings())
			case errors.Is(err, config.ErrSettingsInvalid):
				adminError(w, http.StatusBadRequest, "invalid_settings")
			case errors.Is(err, config.ErrSettingsLocked):
				adminError(w, http.StatusConflict, "settings_locked")
			default:
				adminError(w, http.StatusServiceUnavailable, "settings_storage_unavailable")
			}
			return
		}
		view = a.Settings
	case adminAPI + "library":
		view = func() any {
			q := r.URL.Query()
			offset, err := strconv.Atoi(q.Get("offset"))
			if q.Get("offset") == "" {
				err = nil
			}
			search := q.Get("q")
			if err != nil || offset < 0 || len(search) > 200 {
				return nil
			}
			return a.Library(offset, search)
		}
	case adminAPI + "queue":
		allow = "GET, HEAD, PUT"
		if r.Method == http.MethodPut {
			var input struct {
				IDs []string `json:"ids"`
			}
			if !readAdminJSON(w, r, &input) {
				return
			}
			if input.IDs == nil {
				adminError(w, http.StatusBadRequest, "invalid_queue")
				return
			}
			switch a.ReplaceQueue(input.IDs) {
			case http.StatusNoContent:
				w.WriteHeader(http.StatusNoContent)
			case http.StatusBadRequest:
				adminError(w, http.StatusBadRequest, "invalid_queue")
			default:
				adminError(w, http.StatusServiceUnavailable, "queue_save_failed")
			}
			return
		}
		view = a.Queue
	case adminAPI + "skip", adminAPI + "rescan":
		allow = "POST"
		if r.Method == http.MethodPost {
			if r.ContentLength != 0 {
				adminError(w, http.StatusBadRequest, "unexpected_body")
				return
			}
			if r.URL.Path == adminAPI+"skip" && !a.Skip() {
				adminError(w, http.StatusConflict, "no_active_item")
				return
			}
			if r.URL.Path == adminAPI+"rescan" && !a.Rescan() {
				adminError(w, http.StatusConflict, "rescan_pending")
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
	default:
		adminError(w, http.StatusNotFound, "not_found")
		return
	}
	if allow == "" {
		allow = "GET, HEAD"
	}
	if !read || allow == "POST" {
		w.Header().Set("Allow", allow)
		adminError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if file != "" {
		data, err := console.ReadFile("console/" + file)
		if err != nil {
			adminError(w, http.StatusInternalServerError, "asset_unavailable")
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
		return
	}
	if data := view(); data != nil {
		adminJSON(w, http.StatusOK, data)
	} else {
		adminError(w, http.StatusBadRequest, "invalid_query")
	}
}

func readAdminJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		adminError(w, http.StatusUnsupportedMediaType, "json_required")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			adminError(w, http.StatusRequestEntityTooLarge, "body_too_large")
		} else if errors.Is(err, config.ErrSettingsInvalid) {
			adminError(w, http.StatusBadRequest, "invalid_settings")
		} else {
			adminError(w, http.StatusBadRequest, "invalid_json")
		}
		return false
	}
	if dec.Decode(new(any)) != io.EOF {
		adminError(w, http.StatusBadRequest, "invalid_json")
		return false
	}
	return true
}

func adminJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func adminError(w http.ResponseWriter, status int, code string) {
	adminJSON(w, status, map[string]string{"error": code})
}
