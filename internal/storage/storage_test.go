package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"central-server/pkg/protocol"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMigrationsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatalf("открытие №%d: %v", i+1, err)
		}
		var mode string
		if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("journal_mode = %q, err = %v", mode, err)
		}
		s.Close()
	}
}

func TestTelemetryColumnsMatchProtocol(t *testing.T) {
	s := openTest(t)
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info('telemetry')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	for _, f := range protocol.Fields {
		if !cols[f.Name] {
			t.Errorf("в таблице telemetry нет колонки %s", f.Name)
		}
	}
}

func TestDevices(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	d, err := s.CreateDevice(ctx, "GH-01", "Теплица 1", "hash1")
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusOffline || d.Name != "Теплица 1" {
		t.Fatalf("device = %+v", d)
	}
	if _, err := s.CreateDevice(ctx, "GH-01", "дубль", "hash2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("дубль uid: err = %v", err)
	}
	if _, err := s.GetDevice(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if got, err := s.DeviceByTokenHash(ctx, "hash1"); err != nil || got.UID != "GH-01" {
		t.Fatalf("by token: %+v, %v", got, err)
	}
	if err := s.RenameDevice(ctx, "nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rename: %v", err)
	}

	must(t, s.SetDeviceOnline(ctx, "GH-01", true, 1000))
	must(t, s.MarkSeen(ctx, "GH-01", 7, 2000))
	must(t, s.SetDeviceOnline(ctx, "GH-01", false, 1500)) // время активности не уменьшается
	d, _ = s.GetDevice(ctx, "GH-01")
	if d.Status != StatusOffline || d.LastSeq != 7 || d.LastSeenMS != 2000 {
		t.Fatalf("device = %+v", d)
	}
	if err := s.MarkSeen(ctx, "nope", 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MarkSeen несуществующего: %v", err)
	}

	must(t, s.SetChannelRequested(ctx, "GH-01", "LIGHT_W", 500, 1))
	must(t, s.SetChannelState(ctx, "GH-01", "LIGHT_R", 300, 300, 2))
	st, err := s.ChannelStates(ctx, "GH-01")
	if err != nil {
		t.Fatal(err)
	}
	if st["LIGHT_W"].Requested != 500 || st["LIGHT_W"].Confirmed != 0 || st["LIGHT_R"].Confirmed != 300 {
		t.Fatalf("channels = %+v", st)
	}
}

func TestTelemetryIdempotentAndQuality(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.CreateDevice(ctx, "GH-01", "Т1", "h"); err != nil {
		t.Fatal(err)
	}
	frame := protocol.TelemetryPayload{
		"temp_in": {V: 2345, Q: protocol.QualityValid},
		"co2":     {V: 9999, Q: protocol.QualitySensorError},
		"leak":    protocol.Flag(true, protocol.QualityValid),
	}.Physical()

	ok, err := s.InsertTelemetry(ctx, "GH-01", 1000, 1, frame)
	if err != nil || !ok {
		t.Fatalf("insert: %v %v", ok, err)
	}
	ok, err = s.InsertTelemetry(ctx, "GH-01", 1000, 1, frame)
	if err != nil || ok {
		t.Fatalf("повтор seq должен игнорироваться: %v %v", ok, err)
	}
	if n, _ := s.CountTelemetry(ctx, "GH-01", 0, 5000); n != 1 {
		t.Fatalf("строк %d, ожидалась 1", n)
	}

	row, err := s.LatestTelemetry(ctx, "GH-01")
	if err != nil || row == nil {
		t.Fatalf("latest: %v %v", row, err)
	}
	if v := row.Values["temp_in"]; v.Value != 23.45 || v.Quality != protocol.QualityValid {
		t.Errorf("temp_in = %+v", v)
	}
	if v := row.Values["co2"]; v.Value != nil || v.Quality != protocol.QualitySensorError {
		t.Errorf("co2 = %+v", v)
	}
	if v := row.Values["leak"]; v.Value != true {
		t.Errorf("leak = %+v", v)
	}
	if _, ok := row.Values["ppfd"]; ok {
		t.Error("поля ppfd не было в кадре")
	}

	// прореживание: кадры на 12…21 с, шаг 5 с → интервалы [10,15), [15,20), [20,25) → 3 кадра
	for i := int64(2); i <= 11; i++ {
		if _, err := s.InsertTelemetry(ctx, "GH-01", 10_000+i*1000, i, frame); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.QueryTelemetry(ctx, "GH-01", 12_000, 21_000, 0, 0)
	if err != nil || len(all) != 10 {
		t.Fatalf("all = %d, %v", len(all), err)
	}
	thin, err := s.QueryTelemetry(ctx, "GH-01", 12_000, 21_000, 5000, 0)
	if err != nil || len(thin) != 3 || thin[0].TS != 12_000 || thin[1].TS != 15_000 || thin[2].TS != 20_000 {
		t.Fatalf("thin = %d, %v", len(thin), err)
	}

	s.CreateDevice(ctx, "GH-02", "Т2", "h2")
	s.InsertTelemetry(ctx, "GH-02", 500, 1, frame)
	latest, err := s.LatestTelemetryAll(ctx)
	if err != nil || len(latest) != 2 || latest["GH-01"].TS != 21_000 || latest["GH-02"].TS != 500 {
		t.Fatalf("latest all = %+v, %v", latest, err)
	}

	n, err := s.DeleteTelemetryBefore(ctx, 12_000)
	if err != nil || n != 2 {
		t.Fatalf("retention: %d, %v", n, err)
	}
	if n, _ := s.CountTelemetry(ctx, "GH-01", 0, 1<<62); n != 10 {
		t.Fatalf("после retention осталось %d кадров", n)
	}
}

func TestEvents(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.CreateDevice(ctx, "GH-01", "Т1", "h")
	ok, err := s.InsertEvent(ctx, "GH-01", 100, 5, "pump_start", []byte(`{"reason":"auto"}`))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, _ := s.InsertEvent(ctx, "GH-01", 100, 5, "pump_start", nil); ok {
		t.Fatal("повтор seq события")
	}
	ev, err := s.ListEvents(ctx, "GH-01", 0, 1000, 10)
	if err != nil || len(ev) != 1 || ev[0].Kind != "pump_start" || string(ev[0].Data) != `{"reason":"auto"}` {
		t.Fatalf("events = %+v, %v", ev, err)
	}
}

func TestUsersAndAssignments(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	u, err := s.CreateUser(ctx, "ivanov", "hash", "STUDENT", "Иванов")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, "ivanov", "hash", "STUDENT", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("дубль логина: %v", err)
	}
	role := "TEACHER"
	u2, err := s.UpdateUser(ctx, u.ID, UserPatch{Role: &role})
	if err != nil || u2.Role != "TEACHER" || u2.FullName != "Иванов" || u2.PasswordHash != "hash" {
		t.Fatalf("update = %+v, %v", u2, err)
	}

	s.CreateDevice(ctx, "GH-01", "Т1", "h1")
	s.CreateDevice(ctx, "GH-02", "Т2", "h2")
	must(t, s.SetAssignment(ctx, "GH-01", &u.ID))
	if ok, _ := s.IsAssigned(ctx, "GH-01", u.ID); !ok {
		t.Fatal("должен быть назначен")
	}
	if ok, _ := s.IsAssigned(ctx, "GH-02", u.ID); ok {
		t.Fatal("не должен быть назначен")
	}
	if a, err := s.AssignedUser(ctx, "GH-01"); err != nil || a == nil || a.ID != u.ID {
		t.Fatalf("assigned = %+v, %v", a, err)
	}
	if a, err := s.AssignedUser(ctx, "GH-02"); err != nil || a != nil {
		t.Fatalf("assigned = %+v, %v", a, err)
	}
	missing := int64(999)
	if err := s.SetAssignment(ctx, "GH-01", &missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("несуществующий пользователь: %v", err)
	}
	must(t, s.SetAssignment(ctx, "GH-01", nil))
	if uids, _ := s.DevicesForUser(ctx, u.ID); len(uids) != 0 {
		t.Fatalf("uids = %v", uids)
	}

	must(t, s.SetAssignment(ctx, "GH-02", &u.ID))
	must(t, s.DeleteUser(ctx, u.ID))
	if a, _ := s.AssignedUser(ctx, "GH-02"); a != nil {
		t.Fatal("назначение должно удаляться вместе с пользователем")
	}
}

func TestCommands(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.CreateDevice(ctx, "GH-01", "Т1", "h")
	u, _ := s.CreateUser(ctx, "u", "h", "TEACHER", "")

	sent, err := s.CreateCommand(ctx, "GH-01", u.ID, "LIGHT_W", "", 500, CmdSent)
	if err != nil {
		t.Fatal(err)
	}
	pending, _ := s.CreateCommand(ctx, "GH-01", u.ID, "PUMP_IRR", "", 1, CmdPendingOffline)

	v := int64(500)
	got, err := s.UpdateCommand(ctx, sent.ID, CmdApplied, "", &v)
	if err != nil || got.Status != CmdApplied || got.ConfirmedValue == nil || *got.ConfirmedValue != 500 {
		t.Fatalf("update = %+v, %v", got, err)
	}

	expired, err := s.ExpirePendingCommands(ctx, "GH-01")
	if err != nil || len(expired) != 1 || expired[0].ID != pending.ID || expired[0].Status != CmdExpired {
		t.Fatalf("expired = %+v, %v", expired, err)
	}

	late, _ := s.CreateCommand(ctx, "GH-01", u.ID, "FAN_MAIN", "", 100, CmdSent)
	timed, err := s.TimeoutSentCommands(ctx, NowMS()+1000)
	if err != nil || len(timed) != 1 || timed[0].ID != late.ID {
		t.Fatalf("timeout = %+v, %v", timed, err)
	}
	list, _ := s.ListCommands(ctx, "GH-01", 10)
	if len(list) != 3 || list[0].ID != late.ID {
		t.Fatalf("list = %+v", list)
	}
}

func TestAudit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	u, _ := s.CreateUser(ctx, "eng", "h", "ENGINEER", "")
	must(t, s.AddAudit(ctx, u.ID, "device.register", map[string]string{"uid": "GH-01"}))
	must(t, s.AddAudit(ctx, 0, "system.start", nil))
	list, err := s.ListAudit(ctx, 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("audit = %+v, %v", list, err)
	}
	if list[0].UserID != nil || list[1].Login != "eng" || string(list[1].Details) != `{"uid":"GH-01"}` {
		t.Fatalf("audit = %+v", list)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAlarmLifecycle(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.CreateDevice(ctx, "GH-01", "Т1", "h")
	u, _ := s.CreateUser(ctx, "t", "h", "TEACHER", "")
	active := func() []Alarm {
		list, err := s.ListAlarms(ctx, AlarmFilter{ActiveOnly: true})
		must(t, err)
		return list
	}

	// критическая авария: причина устранена, но без подтверждения авария остаётся открытой
	a, changed, err := s.OpenAlarm(ctx, "GH-01", "LEAK", "CRITICAL", "протечка", 100)
	if err != nil || !changed || !a.RequireAck {
		t.Fatal(a, changed, err)
	}
	if a2, changed, _ := s.OpenAlarm(ctx, "GH-01", "LEAK", "CRITICAL", "протечка", 200); changed || a2.ID != a.ID {
		t.Fatalf("повторное открытие должно вернуть ту же аварию: %+v %v", a2, changed)
	}
	cleared, err := s.ClearAlarms(ctx, "GH-01", "LEAK", 300)
	if err != nil || len(cleared) != 1 || *cleared[0].ClearedAt != 300 || cleared[0].ClosedAt != nil {
		t.Fatalf("после устранения причины: %+v %v", cleared, err)
	}
	if len(active()) != 1 {
		t.Fatal("критическая авария не должна закрываться без подтверждения")
	}
	// причина вернулась — та же авария снова активна
	if a3, changed, _ := s.OpenAlarm(ctx, "GH-01", "LEAK", "CRITICAL", "", 350); !changed || a3.ID != a.ID || a3.ClearedAt != nil {
		t.Fatalf("повторная протечка: %+v %v", a3, changed)
	}
	// подтверждение при активной причине не закрывает
	acked, changed, err := s.AckAlarm(ctx, a.ID, u.ID, 400)
	if err != nil || !changed || *acked.AckedAt != 400 || *acked.AckedBy != u.ID || acked.ClosedAt != nil {
		t.Fatalf("ack: %+v %v %v", acked, changed, err)
	}
	if again, changed, _ := s.AckAlarm(ctx, a.ID, u.ID, 999); changed || *again.AckedAt != 400 {
		t.Fatal("повторный ack не должен ничего менять")
	}
	// устранена после подтверждения — закрывается
	closed, _ := s.ClearAlarms(ctx, "GH-01", "LEAK", 500)
	if len(closed) != 1 || closed[0].ClosedAt == nil || *closed[0].ClosedAt != 500 || len(active()) != 0 {
		t.Fatalf("закрытие: %+v", closed)
	}

	// критическая: сначала устранена, потом подтверждена — закрывается при подтверждении
	b, _, _ := s.OpenAlarm(ctx, "GH-01", "BROWNOUT", "CRITICAL", "", 600)
	s.ClearAlarms(ctx, "GH-01", "BROWNOUT", 700)
	if b2, _, _ := s.AckAlarm(ctx, b.ID, u.ID, 800); b2.ClosedAt == nil || *b2.ClosedAt != 800 {
		t.Fatalf("подтверждение устранённой аварии должно её закрыть: %+v", b2)
	}

	// предупреждение закрывается само
	s.OpenAlarm(ctx, "GH-01", "LOW_WATER", "WARNING", "", 900)
	if c, _ := s.ClearAlarms(ctx, "GH-01", "LOW_WATER", 950); len(c) != 1 || c[0].ClosedAt == nil || c[0].RequireAck {
		t.Fatalf("предупреждение: %+v", c)
	}

	if none, _ := s.ListAlarms(ctx, AlarmFilter{UIDs: []string{}}); len(none) != 0 {
		t.Fatal("пустой список теплиц → пустой результат")
	}
	if mine, _ := s.ListAlarms(ctx, AlarmFilter{UIDs: []string{"GH-01"}}); len(mine) != 3 {
		t.Fatalf("mine = %d", len(mine))
	}
	if period, _ := s.ListAlarms(ctx, AlarmFilter{From: 0, To: 650}); len(period) != 2 {
		t.Fatalf("аварии за период: %d", len(period))
	}
}

func TestLimitsAndSettings(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.CreateDevice(ctx, "GH-01", "Т1", "h")
	u, _ := s.CreateUser(ctx, "t", "h", "TEACHER", "")

	must(t, s.SetChannelLimits(ctx, "GH-01", map[string]*Limit{"LIGHT_W": {0, 600}, "PUMP_IRR": {0, 0}}, u.ID, 1))
	l, err := s.ChannelLimits(ctx, "GH-01")
	if err != nil || len(l) != 2 || l["LIGHT_W"].Max != 600 {
		t.Fatalf("limits = %+v %v", l, err)
	}
	must(t, s.SetChannelLimits(ctx, "GH-01", map[string]*Limit{"PUMP_IRR": nil, "LIGHT_W": {100, 500}}, u.ID, 2))
	l, _ = s.ChannelLimits(ctx, "GH-01")
	if len(l) != 1 || l["LIGHT_W"] != (Limit{100, 500}) {
		t.Fatalf("limits = %+v", l)
	}
	if err := s.SetChannelLimits(ctx, "nope", map[string]*Limit{"LIGHT_W": {0, 1}}, u.ID, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("несуществующая теплица: %v", err)
	}

	if _, ok, err := s.IntSetting(ctx, SettingRetentionDays); ok || err != nil {
		t.Fatal("настройка не задана", ok, err)
	}
	must(t, s.SetIntSetting(ctx, SettingRetentionDays, 90))
	must(t, s.SetIntSetting(ctx, SettingRetentionDays, 120))
	if v, ok, err := s.IntSetting(ctx, SettingRetentionDays); !ok || v != 120 || err != nil {
		t.Fatal(v, ok, err)
	}
}
