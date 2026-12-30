// Package kit is the self-contained transport & host-utility kit for the standalone rclone plugin.
// Pure standard library, zero external dependencies.
package kit

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Block struct {
	Label     string `json:"label"`
	Value     string `json:"value"`
	Tone      string `json:"tone,omitempty"`
	ValueOnly bool   `json:"valueOnly,omitempty"`
}

type DetailItem struct {
	Text        string `json:"text"`
	Href        string `json:"href,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Description string `json:"description,omitempty"`
	HrefLAN     string `json:"href_lan,omitempty"`
	HrefWAN     string `json:"href_wan,omitempty"`
}

type SourceError struct {
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

type Cell struct {
	ID          string       `json:"id,omitempty"`
	Title       string       `json:"title"`
	Status      string       `json:"status"`
	Summary     string       `json:"summary"`
	Href        string       `json:"href,omitempty"`
	Zone        string       `json:"zone,omitempty"`
	Order       int          `json:"order,omitempty"`
	StaleAfter  int          `json:"stale_after,omitempty"`
	Source      string       `json:"source,omitempty"`
	Icon        string       `json:"icon,omitempty"`
	Variant     string       `json:"variant,omitempty"`
	Abbr        string       `json:"abbr,omitempty"`
	MaxBlocks   int          `json:"max_blocks,omitempty"`
	Detail      []DetailItem `json:"detail,omitempty"`
	Blocks      []Block      `json:"blocks,omitempty"`
	SourceError *SourceError `json:"source_error,omitempty"`
	UpdatedAt   int64        `json:"updated_at"`
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func ConfigRoot() string {
	if env := strings.TrimSpace(os.Getenv("IHUB_CONFIG_DIR")); env != "" {
		return expandHome(env)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".ihub")
}

func ConfiguredLocale() string {
	raw, err := os.ReadFile(filepath.Join(ConfigRoot(), "ihub.yaml"))
	if err != nil {
		return "zh-CN"
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || line[0] == ' ' || line[0] == '\t' || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "locale:") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "locale:"))
			v = strings.Trim(strings.Trim(v, `"'`), " ")
			if v != "" {
				return v
			}
		}
	}
	return "zh-CN"
}

func IsZh(locale string) bool {
	return strings.HasPrefix(strings.ToLower(locale), "zh")
}

func Locale(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-IHub-Locale")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.URL.Query().Get("locale")); v != "" {
		return v
	}
	return ConfiguredLocale()
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteFileAtomic writes data via a temp file + rename so readers never see partial files.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ihub-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Run serves h on IHUB_LISTEN (unix:// or tcp://) with X-IHub-Token auth, /health, panic recovery,
// graceful SIGTERM/SIGINT shutdown, and a parent-death watchdog so no orphans ever linger.
func Run(name string, h http.Handler) error {
	token := strings.TrimSpace(os.Getenv("IHUB_TOKEN"))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[%s] panic on %s: %v", name, r.URL.Path, rec)
				WriteJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": fmt.Sprint(rec)})
			}
		}()
		if token != "" {
			got := r.Header.Get("X-IHub-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				WriteJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
				return
			}
		}
		if r.Method == http.MethodGet && r.URL.Path == "/health" {
			WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "plugin": name})
			return
		}
		h.ServeHTTP(w, r)
	})

	listenURI := strings.TrimSpace(os.Getenv("IHUB_LISTEN"))
	if listenURI == "" {
		listenURI = "tcp://127.0.0.1:0"
	}
	var ln net.Listener
	var err error
	switch {
	case strings.HasPrefix(listenURI, "unix://"):
		sockPath := strings.TrimPrefix(listenURI, "unix://")
		_ = os.MkdirAll(filepath.Dir(sockPath), 0o755)
		_ = os.Remove(sockPath)
		ln, err = net.Listen("unix", sockPath)
		if err == nil {
			_ = os.Chmod(sockPath, 0o600)
		}
	case strings.HasPrefix(listenURI, "tcp://"):
		addr := strings.TrimPrefix(listenURI, "tcp://")
		ln, err = net.Listen("tcp", addr)
		if err == nil {
			_, port, _ := net.SplitHostPort(ln.Addr().String())
			fmt.Printf("{\"addr\":\"127.0.0.1:%s\"}\n", port)
			_ = os.Stdout.Sync()
		}
	default:
		err = errors.New("unsupported IHUB_LISTEN scheme: " + listenURI)
	}
	if err != nil {
		return err
	}

	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	initialPPID := os.Getppid()
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if ppid := os.Getppid(); initialPPID != 1 && ppid != initialPPID {
				if strings.Contains(listenURI, "unix://") {
					_ = os.Remove(strings.TrimPrefix(listenURI, "unix://"))
				}
				os.Exit(0)
			}
		}
	}()

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
