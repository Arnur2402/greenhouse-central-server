package simulator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// serveControl — HTTP-управление симулятором для показа отказов:
//
//	GET  /                      состояние всех теплиц
//	POST /{uid}/{action}        действие над теплицей
//
// Действия: leak, leak-clear, offline[?seconds=N], online, sensor-error[?field=co2], sensor-ok,
// low-water, refill, brownout, brownout-clear, door-open, door-close.
func (s *Sim) serveControl(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		type row struct {
			UID       string `json:"uid"`
			Mode      string `json:"mode"`
			Connected bool   `json:"connected"`
			Buffered  int    `json:"buffered"`
			Offline   bool   `json:"forced_offline"`
		}
		out := []row{}
		for _, h := range s.Houses {
			connected, buffered, forced := h.Link.Status()
			out = append(out, row{h.UID, h.Model.State().Mode, connected, buffered, forced})
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /{uid}/{action}", func(w http.ResponseWriter, r *http.Request) {
		h := s.House(r.PathValue("uid"))
		if h == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "нет такой теплицы"})
			return
		}
		action := r.PathValue("action")
		if err := s.act(h, action, r); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.log.Info("действие над симулированной теплицей", "uid", h.UID, "action", action)
		writeJSON(w, http.StatusOK, map[string]string{"uid": h.UID, "action": action, "status": "ok"})
	})

	srv := &http.Server{Addr: s.cfg.ControlAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shCtx)
	}()
	s.log.Info("HTTP-управление симулятором", "addr", s.cfg.ControlAddr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Sim) act(h *House, action string, r *http.Request) error {
	switch action {
	case "leak":
		h.Model.SetLeak(true)
	case "leak-clear":
		h.Model.SetLeak(false)
	case "offline":
		seconds, _ := strconv.Atoi(r.URL.Query().Get("seconds"))
		h.Link.ForceOffline(time.Duration(seconds) * time.Second)
	case "online":
		h.Link.Online()
	case "sensor-error":
		field := r.URL.Query().Get("field")
		if field == "" {
			field = "co2"
		}
		return h.Model.SetSensorError(field)
	case "sensor-ok":
		return h.Model.SetSensorError("")
	case "low-water":
		h.Model.SetWater(5)
	case "refill":
		h.Model.Refill()
	case "brownout":
		h.Model.SetBrownout(true)
	case "brownout-clear":
		h.Model.SetBrownout(false)
	case "door-open":
		h.Model.SetDoor(true)
	case "door-close":
		h.Model.SetDoor(false)
	default:
		return errors.New("неизвестное действие " + action)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
