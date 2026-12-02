package api

import (
	"errors"
	"net/http"
	"strings"

	"central-server/internal/auth"
	"central-server/internal/storage"
	"central-server/internal/telemetry"
	"central-server/pkg/protocol"
)

func (a *API) registerGreenhouseRoutes() {
	a.mux.Handle("GET /api/meta", a.authed(a.meta))
	a.mux.Handle("GET /api/greenhouses", a.authed(a.listGreenhouses))
	a.mux.Handle("GET /api/greenhouses/{uid}", a.authed(a.getGreenhouse))
	a.mux.Handle("GET /api/greenhouses/{uid}/telemetry", a.authed(a.telemetryHistory))
	a.mux.Handle("GET /api/greenhouses/{uid}/events", a.authed(a.listEvents))
	a.mux.Handle("GET /api/greenhouses/{uid}/dli", a.authed(a.dli))
	a.mux.Handle("PUT /api/greenhouses/{uid}/assignment", a.authed(a.setAssignment, auth.RoleTeacher, auth.RoleEngineer))
	a.mux.Handle("GET /api/alarms", a.authed(a.listAlarms))
}

// meta — справочник для фронтенда: поля телеметрии, каналы, режимы, коды аварий.
func (a *API) meta(w http.ResponseWriter, r *http.Request, _ *storage.User) {
	type field struct {
		protocol.FieldMeta
		Type string `json:"type"`
	}
	fields := make([]field, len(protocol.Fields))
	for i, f := range protocol.Fields {
		fields[i] = field{FieldMeta: f, Type: "number"}
		if f.Kind == protocol.KindBool {
			fields[i].Type = "bool"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"fields":      fields,
		"derived":     protocol.DerivedFields,
		"channels":    protocol.Channels,
		"modes":       protocol.Modes,
		"alarm_codes": protocol.AlarmCodes,
		"qualities":   []protocol.Quality{protocol.QualityValid, protocol.QualityStale, protocol.QualitySensorError},
	})
}

// greenhouse проверяет доступ пользователя к теплице из пути и возвращает её.
// При отказе сам пишет ответ (403 или 404) и возвращает false.
func (a *API) greenhouse(w http.ResponseWriter, r *http.Request, u *storage.User) (*storage.Device, bool) {
	uid := r.PathValue("uid")
	if !auth.SeesAll(u) {
		ok, err := a.Store.IsAssigned(r.Context(), uid, u.ID)
		if err != nil {
			a.serverError(w, r, err)
			return nil, false
		}
		if !ok {
			writeError(w, http.StatusForbidden, "нет доступа к этой теплице")
			return nil, false
		}
	}
	dev, err := a.Store.GetDevice(r.Context(), uid)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "теплица не найдена")
		return nil, false
	}
	if err != nil {
		a.serverError(w, r, err)
		return nil, false
	}
	return dev, true
}

type studentBrief struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	FullName string `json:"full_name"`
}

type greenhouseView struct {
	storage.Device
	ActiveAlarms []storage.Alarm                 `json:"active_alarms"`
	Latest       *storage.TelemetryRow           `json:"latest"`
	Student      *studentBrief                   `json:"student"`
	Channels     map[string]storage.ChannelState `json:"channels,omitempty"`
	// ChannelsStale — теплица не на связи: состояние каналов последнее известное, а не текущее.
	ChannelsStale bool `json:"channels_stale"`
	// LatestStale — теплица не на связи: последние значения устарели, хотя датчики и считали их достоверными
	// (спецификация, разделы 9.1, 17: устаревшее число не должно восприниматься как текущее).
	LatestStale bool `json:"latest_stale"`
}

// greenhouseViews собирает карточки теплиц тремя запросами на весь список, а не тремя на каждую теплицу.
func (a *API) greenhouseViews(r *http.Request, devices []storage.Device) ([]*greenhouseView, error) {
	ctx := r.Context()
	uids := make([]string, len(devices))
	for i, d := range devices {
		uids[i] = d.UID
	}
	alarms, err := a.Store.ListAlarms(ctx, storage.AlarmFilter{ActiveOnly: true, UIDs: uids})
	if err != nil {
		return nil, err
	}
	latest, err := a.Store.LatestTelemetryAll(ctx)
	if err != nil {
		return nil, err
	}
	students, err := a.Store.Assignments(ctx)
	if err != nil {
		return nil, err
	}
	byUID := map[string][]storage.Alarm{}
	for _, al := range alarms {
		byUID[al.DeviceUID] = append(byUID[al.DeviceUID], al)
	}
	out := make([]*greenhouseView, 0, len(devices))
	for _, d := range devices {
		v := &greenhouseView{Device: d, ActiveAlarms: byUID[d.UID], ChannelsStale: d.Status != storage.StatusOnline,
			LatestStale: d.Status != storage.StatusOnline}
		if v.ActiveAlarms == nil {
			v.ActiveAlarms = []storage.Alarm{}
		}
		if row, ok := latest[d.UID]; ok {
			v.Latest = &row
		}
		if s, ok := students[d.UID]; ok {
			v.Student = &studentBrief{ID: s.ID, Login: s.Login, FullName: s.FullName}
		}
		out = append(out, v)
	}
	return out, nil
}

func (a *API) listGreenhouses(w http.ResponseWriter, r *http.Request, u *storage.User) {
	devices, err := a.Store.ListDevices(r.Context())
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if !auth.SeesAll(u) {
		uids, err := a.Store.DevicesForUser(r.Context(), u.ID)
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		mine := map[string]bool{}
		for _, uid := range uids {
			mine[uid] = true
		}
		filtered := devices[:0]
		for _, d := range devices {
			if mine[d.UID] {
				filtered = append(filtered, d)
			}
		}
		devices = filtered
	}
	out, err := a.greenhouseViews(r, devices)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) getGreenhouse(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	views, err := a.greenhouseViews(r, []storage.Device{*dev})
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	v := views[0]
	if v.Channels, err = a.Store.ChannelStates(r.Context(), dev.UID); err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// period читает from/to (Unix мс). По умолчанию to = сейчас, from = to − defSpanMS.
func period(w http.ResponseWriter, r *http.Request, defSpanMS int64) (from, to int64, ok bool) {
	to, err := queryInt64(r, "to", storage.NowMS())
	if err == nil {
		from, err = queryInt64(r, "from", to-defSpanMS)
	}
	if err == nil && (from < 0 || from > to) {
		err = errors.New("нужно 0 ≤ from ≤ to")
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return 0, 0, false
	}
	return from, to, true
}

// fieldsParam читает ?fields=a,b. Пустой параметр — все поля.
func fieldsParam(w http.ResponseWriter, r *http.Request) ([]protocol.FieldMeta, bool) {
	raw := r.URL.Query().Get("fields")
	if raw == "" {
		return protocol.Fields, true
	}
	var out []protocol.FieldMeta
	for _, name := range strings.Split(raw, ",") {
		f, ok := protocol.Field(strings.TrimSpace(name))
		if !ok {
			writeError(w, http.StatusBadRequest, "неизвестное поле телеметрии: "+name)
			return nil, false
		}
		out = append(out, f)
	}
	return out, true
}

// filterFields оставляет в кадрах только запрошенные поля.
func filterFields(rows []storage.TelemetryRow, fields []protocol.FieldMeta) {
	if len(fields) == len(protocol.Fields) {
		return
	}
	for i := range rows {
		values := make(map[string]protocol.PhysicalValue, len(fields))
		for _, f := range fields {
			if v, ok := rows[i].Values[f.Name]; ok {
				values[f.Name] = v
			}
		}
		rows[i].Values = values
	}
}

const (
	maxHistoryPoints  = 5000 // больше — включается прореживание
	thinHistoryPoints = 2000 // целевое число точек при автоматическом прореживании
)

// telemetryHistory — история телеметрии за период. Параметр step (мс) задаёт прореживание;
// если его нет, а кадров больше maxHistoryPoints, шаг выбирается автоматически.
func (a *API) telemetryHistory(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	from, to, ok := period(w, r, 3600_000)
	if !ok {
		return
	}
	fields, ok := fieldsParam(w, r)
	if !ok {
		return
	}
	step, err := queryInt64(r, "step", 0)
	if err != nil || step < 0 {
		writeError(w, http.StatusBadRequest, "step — неотрицательное число миллисекунд")
		return
	}
	if step == 0 {
		n, err := a.Store.CountTelemetry(r.Context(), dev.UID, from, to)
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		if n > maxHistoryPoints {
			step = (to-from)/thinHistoryPoints + 1
		}
	}
	rows, err := a.Store.QueryTelemetry(r.Context(), dev.UID, from, to, step, maxHistoryPoints)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	filterFields(rows, fields)
	writeJSON(w, http.StatusOK, map[string]any{
		"device_uid": dev.UID, "from": from, "to": to, "step": step,
		"fields": fields, "count": len(rows), "points": rows,
		// true — точек больше лимита, показан только начало периода: увеличьте step или сузьте период
		"truncated": len(rows) >= maxHistoryPoints,
	})
}

// dli — суточный интеграл света (DLI) по валидным значениям PPFD за период (по умолчанию последние сутки).
// Пропуски данных не заполняются: неполнота видна по coverage и complete.
func (a *API) dli(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	from, to, ok := period(w, r, 24*3600_000)
	if !ok {
		return
	}
	acc := telemetry.NewDLI(from, to, telemetry.DLIMaxGap)
	err := a.Store.StreamTelemetry(r.Context(), dev.UID, from, to, func(row storage.TelemetryRow) error {
		pv := row.Values["ppfd"]
		v, valid := pv.Value.(float64)
		acc.Add(row.TS, v, valid && pv.Quality == protocol.QualityValid)
		return nil
	})
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	res := acc.Result()
	writeJSON(w, http.StatusOK, map[string]any{
		"device_uid": dev.UID, "from": from, "to": to,
		"dli_mol_m2": res.MolPerM2, "covered_ms": res.CoveredMS, "coverage": res.Coverage, "complete": res.Complete,
	})
}

func (a *API) listEvents(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	to, err := queryInt64(r, "to", storage.NowMS())
	var from, limit int64
	if err == nil {
		from, err = queryInt64(r, "from", 0)
	}
	if err == nil {
		limit, err = queryInt64(r, "limit", 200)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit = min(max(limit, 1), 1000)
	events, err := a.Store.ListEvents(r.Context(), dev.UID, from, to, int(limit))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, events)
}

// listAlarms — аварии: все для TEACHER/ENGINEER, только своих теплиц для STUDENT.
func (a *API) listAlarms(w http.ResponseWriter, r *http.Request, u *storage.User) {
	f := storage.AlarmFilter{Limit: 500}
	switch r.URL.Query().Get("active") {
	case "", "false", "0":
	case "true", "1":
		f.ActiveOnly = true
	default:
		writeError(w, http.StatusBadRequest, "active должен быть true или false")
		return
	}
	if !auth.SeesAll(u) {
		uids, err := a.Store.DevicesForUser(r.Context(), u.ID)
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		f.UIDs = uids
		if f.UIDs == nil {
			f.UIDs = []string{}
		}
	}
	list, err := a.Store.ListAlarms(r.Context(), f)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// setAssignment назначает теплицу студенту; {"user_id": null} снимает назначение.
func (a *API) setAssignment(w http.ResponseWriter, r *http.Request, u *storage.User) {
	uid := r.PathValue("uid")
	var req struct {
		UserID *int64 `json:"user_id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if _, err := a.Store.GetDevice(r.Context(), uid); errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "теплица не найдена")
		return
	} else if err != nil {
		a.serverError(w, r, err)
		return
	}
	var student *studentBrief
	if req.UserID != nil {
		target, err := a.Store.GetUser(r.Context(), *req.UserID)
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "пользователь не найден")
			return
		}
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		if target.Role != auth.RoleStudent {
			writeError(w, http.StatusBadRequest, "теплицу можно назначить только пользователю с ролью STUDENT")
			return
		}
		student = &studentBrief{ID: target.ID, Login: target.Login, FullName: target.FullName}
	}
	prev, err := a.Store.AssignedUser(r.Context(), uid)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	var oldUserID *int64
	if prev != nil {
		oldUserID = &prev.ID
	}
	if err := a.Store.SetAssignment(r.Context(), uid, req.UserID); err != nil {
		a.serverError(w, r, err)
		return
	}
	if a.Live != nil {
		a.Live.RefreshAccess()
	}
	a.audit(r, u, "assignment.set", map[string]any{"device_uid": uid, "old_user_id": oldUserID, "user_id": req.UserID})
	writeJSON(w, http.StatusOK, map[string]any{"device_uid": uid, "student": student})
}
