package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

func applyHeaders(w http.ResponseWriter, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
}

func corsHeaders(extra map[string]string) map[string]string {
	out := map[string]string{
		"Access-Control-Allow-Origin":  "*",
		"Access-Control-Allow-Methods": "GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS",
		"Access-Control-Allow-Headers": "*, Authorization, Content-Type, X-Ext-Version, X-SKIP-CACHE",
		"Access-Control-Max-Age":       "86400",
		"X-BSB-Mirror":                 "bsb-vps-mirror",
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func (s *Server) sendJSON(w http.ResponseWriter, r *http.Request, status int, data any, extra map[string]string) {
	body, err := json.Marshal(data)
	if err != nil {
		body = []byte(`{"ok":false,"error":"internal_error"}`)
		status = http.StatusInternalServerError
	}
	applyHeaders(w, corsHeaders(extra))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) sendText(w http.ResponseWriter, r *http.Request, status int, text string, extra map[string]string) {
	applyHeaders(w, corsHeaders(extra))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(text))
	}
}

func parseArrayParam(query url.Values, singularKey, pluralKey string) ([]string, error) {
	if query.Has(pluralKey) {
		raw := query.Get(pluralKey)
		var parsed []any
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return nil, fmt.Errorf("invalid %s", pluralKey)
		}
		out := make([]string, 0, len(parsed))
		for _, v := range parsed {
			str, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("invalid %s item", pluralKey)
			}
			out = append(out, str)
		}
		return out, nil
	}
	if values, ok := query[singularKey]; ok && len(values) > 0 {
		out := make([]string, len(values))
		copy(out, values)
		return out, nil
	}
	return nil, nil
}

func generateSegmentUUID() string {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:]) + "0"
}

// FormatListenURL formats net.Addr as an HTTP URL (bracketing IPv6 addresses).
func FormatListenURL(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	if tcpAddr, ok := addr.(*net.TCPAddr); ok {
		ip := tcpAddr.IP.String()
		if strings.Contains(ip, ":") {
			return fmt.Sprintf("http://[%s]:%d", ip, tcpAddr.Port)
		}
		return fmt.Sprintf("http://%s:%d", ip, tcpAddr.Port)
	}
	return "http://" + addr.String()
}

func snapshotVersion(snap *store.Snapshot) int64 {
	if snap == nil {
		return 0
	}
	return snap.UpdatedAt
}

func stringOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == math.Trunc(x) {
			return fmt.Sprintf("%.0f", x)
		}
		return fmt.Sprintf("%v", x)
	case int:
		return fmt.Sprintf("%d", x)
	case int64:
		return fmt.Sprintf("%d", x)
	default:
		return fmt.Sprintf("%v", x)
	}
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return math.NaN()
		}
		return f
	case string:
		var parsed float64
		if _, err := fmt.Sscan(strings.TrimSpace(x), &parsed); err != nil {
			return math.NaN()
		}
		return parsed
	default:
		return math.NaN()
	}
}

func toFloatDefaultZero(v any) float64 {
	f := toFloat(v)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
