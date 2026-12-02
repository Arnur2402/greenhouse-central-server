package api

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"central-server/internal/auth"
	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

func (a *API) registerAdminRoutes() {
	a.mux.Handle("POST /api/alarms/{id}/ack", a.authed(a.ackAlarm, auth.RoleTeacher, auth.RoleEngineer))
	a.mux.Handle("GET /api/audit", a.authed(a.listAudit, auth.RoleEngineer))
	a.mux.Handle("GET /api/greenhouses/{uid}/export", a.authed(a.exportTelemetry))
}

// ackAlarm — пользователь подтверждает, что увидел аварию. Закрывает аварию сама теплица (или сервер).
func (a *API) ackAlarm(w http.ResponseWriter, r *http.Request, u *storage.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "некорректный id")
		return
	}
	alarm, changed, err := a.Alarms.Ack(r.Context(), id, u.ID)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "авария не найдена")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if changed {
		a.audit(r, u, "alarm.ack", map[string]any{"id": id, "device_uid": alarm.DeviceUID, "code": alarm.Code, "closed": alarm.ClosedAt != nil})
	}
	writeJSON(w, http.StatusOK, alarm)
}

func (a *API) listAudit(w http.ResponseWriter, r *http.Request, _ *storage.User) {
	limit, err := queryInt64(r, "limit", 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit = min(max(limit, 1), 2000)
	list, err := a.Store.ListAudit(r.Context(), int(limit))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// exportTelemetry — выгрузка телеметрии за период в CSV или JSON (по умолчанию последние сутки).
// Значение с quality ≠ VALID не выгружается: в CSV — пустая ячейка и колонка quality, в JSON — null.
func (a *API) exportTelemetry(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	from, to, ok := period(w, r, 24*3600_000)
	if !ok {
		return
	}
	fields, ok := fieldsParam(w, r)
	if !ok {
		return
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "json" {
		writeError(w, http.StatusBadRequest, "format должен быть csv или json")
		return
	}
	a.audit(r, u, "telemetry.export", map[string]any{"device_uid": dev.UID, "from": from, "to": to, "format": format})
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="%s_telemetry_%d_%d.%s"`, dev.UID, from, to, format))

	var err error
	if format == "csv" {
		err = a.exportCSV(w, r, dev, from, to, fields)
	} else {
		err = a.exportJSON(w, r, dev, from, to, fields)
	}
	if err != nil {
		// заголовки уже отправлены — остаётся только записать ошибку в лог
		a.Log.Error("экспорт", "uid", dev.UID, "err", err)
	}
}

func (a *API) exportCSV(w http.ResponseWriter, r *http.Request, dev *storage.Device, from, to int64, fields []protocol.FieldMeta) error {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	cw := csv.NewWriter(w)
	header := []string{"ts_ms", "time_utc"}
	for _, f := range fields {
		header = append(header, f.Name, f.Name+"_quality")
	}
	if err := cw.Write(header); err != nil {
		return err
	}
	record := make([]string, len(header))
	err := a.Store.StreamTelemetry(r.Context(), dev.UID, from, to, func(row storage.TelemetryRow) error {
		record[0] = strconv.FormatInt(row.TS, 10)
		record[1] = time.UnixMilli(row.TS).UTC().Format("2006-01-02T15:04:05.000Z")
		for i, f := range fields {
			val, quality := "", ""
			if pv, ok := row.Values[f.Name]; ok {
				quality = string(pv.Quality)
				switch v := pv.Value.(type) {
				case float64:
					val = strconv.FormatFloat(v, 'f', -1, 64)
				case bool:
					val = strconv.FormatBool(v)
				}
			}
			record[2+2*i], record[3+2*i] = val, quality
		}
		return cw.Write(record)
	})
	cw.Flush()
	if err != nil {
		return err
	}
	return cw.Error()
}

func (a *API) exportJSON(w http.ResponseWriter, r *http.Request, dev *storage.Device, from, to int64, fields []protocol.FieldMeta) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	head, err := json.Marshal(map[string]any{
		"device": map[string]string{"uid": dev.UID, "name": dev.Name},
		"from":   from, "to": to, "exported_at": storage.NowMS(), "fields": fields,
	})
	if err != nil {
		return err
	}
	// {"device":…,"fields":…,"rows":[ … ]} — строки пишутся по одной, без загрузки периода в память
	if _, err := w.Write(append(head[:len(head)-1], []byte(`,"rows":[`)...)); err != nil {
		return err
	}
	first := true
	one := make([]storage.TelemetryRow, 1)
	err = a.Store.StreamTelemetry(r.Context(), dev.UID, from, to, func(row storage.TelemetryRow) error {
		one[0] = row
		filterFields(one, fields)
		b, err := json.Marshal(one[0])
		if err != nil {
			return err
		}
		if !first {
			b = append([]byte(",\n"), b...)
		}
		first = false
		_, err = w.Write(b)
		return err
	})
	if err != nil {
		return err
	}
	_, err = w.Write([]byte("]}\n"))
	return err
}
