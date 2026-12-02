package api

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"

	"central-server/internal/auth"
	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

func (a *API) registerComplianceRoutes() {
	a.mux.Handle("GET /api/greenhouses/{uid}/limits", a.authed(a.getLimits))
	a.mux.Handle("PUT /api/greenhouses/{uid}/limits", a.authed(a.setLimits, auth.RoleTeacher, auth.RoleEngineer))
	a.mux.Handle("GET /api/greenhouses/{uid}/journal", a.authed(a.journal))
	a.mux.Handle("GET /api/settings", a.authed(a.getSettings, auth.RoleEngineer))
	a.mux.Handle("PATCH /api/settings", a.authed(a.patchSettings, auth.RoleEngineer))
}

// ---- пределы команд студента ----

type limitView struct {
	Min    int64 `json:"min"`
	Max    int64 `json:"max"`
	Custom bool  `json:"custom"` // false — предел не задан, действует полный диапазон канала
}

func (a *API) limitsView(r *http.Request, uid string) (map[string]limitView, error) {
	set, err := a.Store.ChannelLimits(r.Context(), uid)
	if err != nil {
		return nil, err
	}
	out := make(map[string]limitView, len(protocol.Channels))
	for _, c := range protocol.Channels {
		v := limitView{Min: c.Min, Max: c.Max}
		if l, ok := set[c.ID]; ok {
			v = limitView{Min: l.Min, Max: l.Max, Custom: true}
		}
		out[c.ID] = v
	}
	return out, nil
}

// getLimits — пределы команд студента по каждому каналу. Видны всем, у кого есть доступ к теплице:
// интерфейс студента ограничивает по ним ползунки.
func (a *API) getLimits(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	v, err := a.limitsView(r, dev.UID)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// setLimits — преподаватель задаёт пределы: {"LIGHT_W": {"min": 0, "max": 600}, "PUMP_IRR": null}.
// null снимает предел канала; не упомянутые каналы не меняются. Действуют только на команды студентов.
func (a *API) setLimits(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	var req map[string]*storage.Limit
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req) == 0 {
		writeError(w, http.StatusBadRequest, "укажите хотя бы один канал")
		return
	}
	for ch, l := range req {
		c, ok := protocol.Channel(ch)
		if !ok {
			writeError(w, http.StatusBadRequest, "неизвестный канал "+ch)
			return
		}
		if l != nil && (l.Min < c.Min || l.Max > c.Max || l.Min > l.Max) {
			writeError(w, http.StatusBadRequest, "для "+ch+" нужно "+itoa(c.Min)+" ≤ min ≤ max ≤ "+itoa(c.Max))
			return
		}
	}
	old, err := a.limitsView(r, dev.UID)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if err := a.Store.SetChannelLimits(r.Context(), dev.UID, req, u.ID, storage.NowMS()); err != nil {
		a.serverError(w, r, err)
		return
	}
	updated, err := a.limitsView(r, dev.UID)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	changes := map[string]any{}
	for ch := range req {
		changes[ch] = map[string]limitView{"old": old[ch], "new": updated[ch]}
	}
	a.audit(r, u, "limits.set", map[string]any{"device_uid": dev.UID, "channels": changes})
	writeJSON(w, http.StatusOK, updated)
}

// ---- настройки ----

const maxRetentionDays = 3650

func (a *API) getSettings(w http.ResponseWriter, r *http.Request, _ *storage.User) {
	writeJSON(w, http.StatusOK, map[string]any{"retention_days": a.Telemetry.RetentionDays()})
}

// patchSettings — {"retention_days": 365}. 0 — хранить телеметрию бессрочно.
func (a *API) patchSettings(w http.ResponseWriter, r *http.Request, u *storage.User) {
	var req struct {
		RetentionDays *int64 `json:"retention_days"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.RetentionDays == nil {
		writeError(w, http.StatusBadRequest, "укажите retention_days")
		return
	}
	if *req.RetentionDays < 0 || *req.RetentionDays > maxRetentionDays {
		writeError(w, http.StatusBadRequest, "retention_days: от 0 (бессрочно) до "+itoa(maxRetentionDays))
		return
	}
	old := a.Telemetry.RetentionDays()
	if err := a.Store.SetIntSetting(r.Context(), storage.SettingRetentionDays, *req.RetentionDays); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.Telemetry.SetRetentionDays(int(*req.RetentionDays))
	a.audit(r, u, "settings.update", map[string]any{"retention_days": map[string]any{"old": old, "new": *req.RetentionDays}})
	a.getSettings(w, r, u)
}

// ---- журнал теплицы ----

// journalEntry — запись общего журнала теплицы.
type journalEntry struct {
	TS   int64  `json:"ts"`
	Type string `json:"type"` // event, command, alarm_opened, alarm_cleared, alarm_acked, alarm_closed
	Data any    `json:"data"`
}

// journal — общий журнал теплицы за период: события теплицы, команды пользователей и все этапы аварий
// на одной шкале времени, новые первыми. Спецификация, раздел 18: по журналу восстанавливается причина
// изменения (полив, смена спектра, открытая дверь, авария).
func (a *API) journal(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	from, to, ok := period(w, r, 24*3600_000)
	if !ok {
		return
	}
	limit, err := queryInt64(r, "limit", 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	n := int(min(max(limit, 1), 1000))
	ctx := r.Context()

	events, err := a.Store.ListEvents(ctx, dev.UID, from, to, n)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	cmds, err := a.Store.ListCommandsBetween(ctx, dev.UID, from, to, n)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	alarms, err := a.Store.ListAlarms(ctx, storage.AlarmFilter{UIDs: []string{dev.UID}, From: from, To: to, Limit: n})
	if err != nil {
		a.serverError(w, r, err)
		return
	}

	out := make([]journalEntry, 0, len(events)+len(cmds)+len(alarms))
	for _, e := range events {
		out = append(out, journalEntry{TS: e.TS, Type: "event", Data: e})
	}
	for _, c := range cmds {
		out = append(out, journalEntry{TS: c.CreatedAt, Type: "command", Data: c})
	}
	in := func(ts *int64) bool { return ts != nil && *ts >= from && *ts <= to }
	for _, al := range alarms {
		if in(&al.OpenedAt) {
			out = append(out, journalEntry{TS: al.OpenedAt, Type: "alarm_opened", Data: al})
		}
		for _, st := range []struct {
			ts  *int64
			typ string
		}{{al.ClearedAt, "alarm_cleared"}, {al.AckedAt, "alarm_acked"}, {al.ClosedAt, "alarm_closed"}} {
			if in(st.ts) {
				out = append(out, journalEntry{TS: *st.ts, Type: st.typ, Data: al})
			}
		}
	}
	slices.SortStableFunc(out, func(x, y journalEntry) int { return cmp.Compare(y.TS, x.TS) })
	if len(out) > n {
		out = out[:n]
	}
	writeJSON(w, http.StatusOK, out)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
