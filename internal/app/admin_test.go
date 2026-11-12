package app

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"central-server/pkg/protocol"
)

func (e *testEnv) raw(path, token string) (int, http.Header, string) {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body)
}

func TestAlarmAckAndAudit(t *testing.T) {
	e := newTestEnv(t)
	tok := e.device("GH-01")
	studentID, student := e.user("student", "STUDENT")
	teacherID, teacher := e.user("teacher", "TEACHER")
	assign(e, "GH-01", studentID)

	d := e.dialDevice(tok)
	d.hello("GH-01")
	d.send(protocol.TypeAlarm, 1, protocol.AlarmPayload{Code: "LEAK", Severity: "CRITICAL", Active: true, Message: "протечка"})
	d.ack()

	type alarm struct {
		ID       int64  `json:"id"`
		Code     string `json:"code"`
		AckedAt  *int64 `json:"acked_at"`
		AckedBy  *int64 `json:"acked_by"`
		ClosedAt *int64 `json:"closed_at"`
	}
	var list []alarm
	e.want(200, "GET", "/api/alarms?active=true", teacher, nil, &list)
	if len(list) != 1 || list[0].AckedAt != nil {
		t.Fatalf("аварии: %+v", list)
	}
	path := fmt.Sprintf("/api/alarms/%d/ack", list[0].ID)

	// подтверждать может только TEACHER/ENGINEER
	e.want(403, "POST", path, student, nil, nil)
	e.want(404, "POST", "/api/alarms/99999/ack", teacher, nil, nil)
	var acked alarm
	e.want(200, "POST", path, teacher, nil, &acked)
	if acked.AckedAt == nil || acked.AckedBy == nil || *acked.AckedBy != teacherID || acked.ClosedAt != nil {
		t.Fatalf("после подтверждения: %+v", acked)
	}
	// подтверждённая авария остаётся активной, пока теплица её не снимет
	e.want(200, "GET", "/api/alarms?active=true", teacher, nil, &list)
	if len(list) != 1 {
		t.Fatalf("подтверждённая авария должна оставаться активной: %+v", list)
	}
	d.send(protocol.TypeAlarm, 2, protocol.AlarmPayload{Code: "LEAK", Active: false})
	d.ack()
	e.want(200, "GET", "/api/alarms?active=true", teacher, nil, &list)
	if len(list) != 0 {
		t.Fatalf("авария должна закрыться: %+v", list)
	}
	e.want(200, "GET", "/api/alarms", teacher, nil, &list)
	if len(list) != 1 || list[0].ClosedAt == nil || list[0].AckedAt == nil {
		t.Fatalf("история аварий: %+v", list)
	}

	// журнал действий
	e.want(403, "GET", "/api/audit", teacher, nil, nil)
	var audit []struct {
		Login   string          `json:"login"`
		Action  string          `json:"action"`
		Details json.RawMessage `json:"details"`
	}
	e.want(200, "GET", "/api/audit", e.admin, nil, &audit)
	seen := map[string]string{}
	for _, a := range audit {
		seen[a.Action] = a.Login
	}
	for action, login := range map[string]string{
		"device.register": "admin", "user.create": "admin", "assignment.set": "admin", "alarm.ack": "teacher",
	} {
		if seen[action] != login {
			t.Errorf("в журнале нет %s от %s: %v", action, login, seen)
		}
	}
}

func TestExport(t *testing.T) {
	e := newTestEnv(t)
	tok := e.device("GH-01")
	e.device("GH-02")
	studentID, student := e.user("student", "STUDENT")
	assign(e, "GH-01", studentID)

	d := e.dialDevice(tok)
	d.hello("GH-01")
	base := time.Now().UnixMilli() - 10_000
	for i := int64(1); i <= 3; i++ {
		env, _ := protocol.NewEnvelope(protocol.TypeTelemetry, i, base+i*1000, sampleFrame())
		b, _ := json.Marshal(env)
		d.conn.Write(t.Context(), 1, b)
	}
	for d.ack() != 3 {
	}

	// CSV
	code, hdr, body := e.raw("/api/greenhouses/GH-01/export?format=csv&fields=temp_in,co2,leak", student)
	if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/csv") || !strings.Contains(hdr.Get("Content-Disposition"), "GH-01_telemetry_") {
		t.Fatalf("csv: код %d, заголовки %v", code, hdr)
	}
	records, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	wantHeader := "ts_ms,time_utc,temp_in,temp_in_quality,co2,co2_quality,leak,leak_quality"
	if len(records) != 4 || strings.Join(records[0], ",") != wantHeader {
		t.Fatalf("csv:\n%s", body)
	}
	row := records[1]
	if row[0] != fmt.Sprint(base+1000) || !strings.HasSuffix(row[1], "Z") || row[2] != "23.45" || row[3] != "VALID" {
		t.Fatalf("строка csv: %v", row)
	}
	// значение с плохим quality — пустая ячейка, quality указан
	if row[4] != "" || row[5] != "SENSOR_ERROR" || row[6] != "false" {
		t.Fatalf("строка csv: %v", row)
	}

	// JSON
	code, hdr, body = e.raw(fmt.Sprintf("/api/greenhouses/GH-01/export?format=json&from=%d&to=%d", base, base+2500), student)
	if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "application/json") {
		t.Fatalf("json: код %d", code)
	}
	var out struct {
		Device struct {
			UID string `json:"uid"`
		} `json:"device"`
		Fields []struct {
			Name string `json:"name"`
			Unit string `json:"unit"`
		} `json:"fields"`
		Rows []struct {
			TS     int64 `json:"ts"`
			Values map[string]struct {
				Value   any    `json:"value"`
				Quality string `json:"quality"`
			} `json:"values"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("json не разбирается: %v\n%s", err, body)
	}
	if out.Device.UID != "GH-01" || len(out.Fields) != 17 || len(out.Rows) != 2 {
		t.Fatalf("json: device=%+v fields=%d rows=%d", out.Device, len(out.Fields), len(out.Rows))
	}
	if v := out.Rows[0].Values["co2"]; v.Value != nil || v.Quality != "SENSOR_ERROR" {
		t.Fatalf("co2 = %+v", v)
	}

	// пустой период — корректный пустой документ
	_, _, body = e.raw("/api/greenhouses/GH-01/export?format=json&from=1&to=2", student)
	if err := json.Unmarshal([]byte(body), &out); err != nil || len(out.Rows) != 0 {
		t.Fatalf("пустой экспорт: %v\n%s", err, body)
	}

	e.want(400, "GET", "/api/greenhouses/GH-01/export?format=xml", student, nil, nil)
	e.want(403, "GET", "/api/greenhouses/GH-02/export", student, nil, nil)
}
