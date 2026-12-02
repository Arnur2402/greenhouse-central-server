package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"central-server/internal/simulator"
	"central-server/pkg/protocol"
)

type cmdView struct {
	ID             int64  `json:"id"`
	Channel        string `json:"channel"`
	Mode           string `json:"mode"`
	Value          int64  `json:"value"`
	Status         string `json:"status"`
	Reason         string `json:"reason"`
	ConfirmedValue *int64 `json:"confirmed_value"`
}

func (e *testEnv) commandStatus(token, uid string, id int64) cmdView {
	e.t.Helper()
	var list []cmdView
	e.want(200, "GET", "/api/greenhouses/"+uid+"/commands", token, nil, &list)
	for _, c := range list {
		if c.ID == id {
			return c
		}
	}
	e.t.Fatalf("команда %d не найдена", id)
	return cmdView{}
}

func (e *testEnv) channel(token, uid, ch string) (requested, confirmed int64) {
	e.t.Helper()
	var g struct {
		Channels map[string]struct {
			Requested int64 `json:"requested"`
			Confirmed int64 `json:"confirmed"`
		} `json:"channels"`
	}
	e.want(200, "GET", "/api/greenhouses/"+uid, token, nil, &g)
	return g.Channels[ch].Requested, g.Channels[ch].Confirmed
}

func TestCommandFlow(t *testing.T) {
	e := newTestEnv(t)
	tok := e.device("GH-01")
	e.device("GH-02")
	studentID, student := e.user("student", "STUDENT")
	assign(e, "GH-01", studentID)
	path := "/api/greenhouses/GH-01/commands"

	d := e.dialDevice(tok)
	d.hello("GH-01")
	d.send(protocol.TypeState, 1, protocol.StatePayload{Mode: protocol.ModeManual,
		Channels: map[string]protocol.ChannelState{"LIGHT_W": {Requested: 100, Confirmed: 100}}})
	d.ack()
	live := e.dialLive(student)

	// проверка сервера до отправки
	bad := []map[string]any{
		{"channel": "LIGHT_W", "value": 1001},
		{"channel": "LIGHT_W", "value": -1},
		{"channel": "PUMP_IRR", "value": 2},
		{"channel": "HEATER", "value": 1},
		{"channel": "LIGHT_W"},
		{"channel": "LIGHT_W", "value": 1, "mode": "AUTO"},
		{"mode": "TURBO"},
		{"mode": "ALARM"},
		{},
	}
	for _, b := range bad {
		e.want(400, "POST", path, student, b, nil)
	}
	e.want(403, "POST", path, student, map[string]any{"mode": "SERVICE"}, nil)
	e.want(403, "POST", "/api/greenhouses/GH-02/commands", student, map[string]any{"channel": "LIGHT_W", "value": 1}, nil)
	e.want(401, "POST", path, "", map[string]any{"channel": "LIGHT_W", "value": 1}, nil)

	// команда на свет: SENT → теплица получает → APPLIED
	var cmd cmdView
	e.want(202, "POST", path, student, map[string]any{"channel": "LIGHT_W", "value": 500}, &cmd)
	if cmd.Status != "SENT" || cmd.Channel != "LIGHT_W" || cmd.Value != 500 {
		t.Fatalf("cmd = %+v", cmd)
	}
	var got protocol.CommandPayload
	if err := d.read(protocol.TypeCommand).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.CommandID != fmt.Sprint(cmd.ID) || got.Channel != "LIGHT_W" || got.Value != 500 {
		t.Fatalf("теплица получила %+v", got)
	}
	// запрошено уже 500, подтверждено всё ещё 100
	if req, conf := e.channel(student, "GH-01", "LIGHT_W"); req != 500 || conf != 100 {
		t.Fatalf("после отправки: requested=%d confirmed=%d", req, conf)
	}
	if m := live.wait("command_update", "GH-01"); !jsonHas(m.Data, "status", "SENT") {
		t.Fatalf("live: %s", m.Data)
	}

	v := int64(500)
	d.send(protocol.TypeCommandResult, 2, protocol.CommandResultPayload{CommandID: got.CommandID, Status: protocol.ResultApplied, ConfirmedValue: &v})
	d.send(protocol.TypeState, 3, protocol.StatePayload{Mode: protocol.ModeManual,
		Channels: map[string]protocol.ChannelState{"LIGHT_W": {Requested: 500, Confirmed: 500}}})
	for d.ack() != 3 {
	}
	if c := e.commandStatus(student, "GH-01", cmd.ID); c.Status != "APPLIED" || c.ConfirmedValue == nil || *c.ConfirmedValue != 500 {
		t.Fatalf("после результата: %+v", c)
	}
	if req, conf := e.channel(student, "GH-01", "LIGHT_W"); req != 500 || conf != 500 {
		t.Fatalf("после state: requested=%d confirmed=%d", req, conf)
	}
	if m := live.wait("command_update", "GH-01"); !jsonHas(m.Data, "status", "APPLIED") {
		t.Fatalf("live: %s", m.Data)
	}

	// отклонённая теплицей команда
	e.want(202, "POST", path, student, map[string]any{"channel": "PUMP_IRR", "value": 1}, &cmd)
	d.read(protocol.TypeCommand).Decode(&got)
	d.send(protocol.TypeCommandResult, 4, protocol.CommandResultPayload{CommandID: got.CommandID, Status: protocol.ResultRejected, Reason: "протечка: насос заблокирован"})
	for d.ack() != 4 {
	}
	if c := e.commandStatus(student, "GH-01", cmd.ID); c.Status != "REJECTED" || c.Reason == "" {
		t.Fatalf("отклонённая команда: %+v", c)
	}
	// чужой и повторный результат не ломают ничего
	d.send(protocol.TypeCommandResult, 5, protocol.CommandResultPayload{CommandID: "99999", Status: protocol.ResultApplied})
	d.send(protocol.TypeCommandResult, 6, protocol.CommandResultPayload{CommandID: got.CommandID, Status: protocol.ResultApplied})
	for d.ack() != 6 {
	}
	if c := e.commandStatus(student, "GH-01", cmd.ID); c.Status != "REJECTED" {
		t.Fatalf("повторный результат изменил статус: %+v", c)
	}

	// смена режима
	e.want(202, "POST", path, student, map[string]any{"mode": "AUTO"}, &cmd)
	var modeCmd protocol.CommandPayload
	d.read(protocol.TypeCommand).Decode(&modeCmd)
	if modeCmd.Mode != "AUTO" || modeCmd.Channel != "" {
		t.Fatalf("команда режима: %+v", modeCmd)
	}

	// теплица молчит → TIMEOUT
	eventually(t, "TIMEOUT команды без ответа", func() bool {
		return e.commandStatus(student, "GH-01", cmd.ID).Status == "TIMEOUT"
	})
}

func TestCommandToOfflineGreenhouse(t *testing.T) {
	e := newTestEnv(t)
	tok := e.device("GH-01")
	path := "/api/greenhouses/GH-01/commands"

	// теплица ещё ни разу не подключалась
	var cmd cmdView
	e.want(202, "POST", path, e.admin, map[string]any{"channel": "PUMP_IRR", "value": 1}, &cmd)
	if cmd.Status != "PENDING_OFFLINE" {
		t.Fatalf("команда офлайн-теплице: %+v", cmd)
	}
	// намерение не отображается как состояние канала
	if req, conf := e.channel(e.admin, "GH-01", "PUMP_IRR"); req != 0 || conf != 0 {
		t.Fatalf("requested=%d confirmed=%d", req, conf)
	}

	// теплица подключилась, но ещё не сообщила состояние: команды не отправляются (спецификация, раздел 16)
	d := e.dialDevice(tok)
	d.hello("GH-01")
	var early cmdView
	e.want(202, "POST", path, e.admin, map[string]any{"channel": "LIGHT_W", "value": 100}, &early)
	if early.Status != "PENDING_OFFLINE" {
		t.Fatalf("команда до получения state: %+v", early)
	}
	// после state: старые команды EXPIRED и не доставляются, новые — отправляются
	d.send(protocol.TypeState, 1, protocol.StatePayload{Mode: protocol.ModeManual})
	d.ack()
	if c := e.commandStatus(e.admin, "GH-01", early.ID); c.Status != "EXPIRED" {
		t.Fatalf("команда до state после него: %+v", c)
	}
	if c := e.commandStatus(e.admin, "GH-01", cmd.ID); c.Status != "EXPIRED" {
		t.Fatalf("после подключения: %+v", c)
	}
	d.send(protocol.TypePing, 0, nil)
	if env := d.next(); env.Type != protocol.TypePong {
		t.Fatalf("устаревшая команда не должна доставляться, пришло %q", env.Type)
	}
}

// Команды до симулятора и обратно: режим, свет requested → confirmed, отказ насоса при протечке.
func TestCommandsWithSimulator(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	sim, err := simulator.New(ctx, simulator.Config{
		ServerURL: e.srv.URL, Count: 1, UIDPrefix: "GH-", TimeScale: 60,
		Interval: 100 * time.Millisecond, Seed: 1,
		Provision: true, AdminLogin: "admin", AdminPassword: testAdminPassword,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { sim.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	path := "/api/greenhouses/GH-01/commands"
	eventually(t, "теплица ONLINE", func() bool { return e.deviceStatus("GH-01") == "ONLINE" })

	send := func(body map[string]any) int64 {
		var cmd cmdView
		e.want(202, "POST", path, e.admin, body, &cmd)
		return cmd.ID
	}
	status := func(id int64, want string) cmdView {
		var c cmdView
		eventually(t, "статус команды "+want, func() bool {
			c = e.commandStatus(e.admin, "GH-01", id)
			return c.Status == want
		})
		return c
	}

	// в AUTO симулятор отклоняет ручную команду
	if c := status(send(map[string]any{"channel": "LIGHT_W", "value": 300}), "REJECTED"); c.Reason == "" {
		t.Fatalf("нет причины отказа: %+v", c)
	}
	status(send(map[string]any{"mode": "MANUAL"}), "APPLIED")
	eventually(t, "режим MANUAL на сервере", func() bool {
		d, _ := e.app.Store.GetDevice(ctx, "GH-01")
		return d.Mode == protocol.ModeManual
	})

	// свет: requested меняется сразу, confirmed догоняет
	status(send(map[string]any{"channel": "LIGHT_W", "value": 300}), "APPLIED")
	eventually(t, "LIGHT_W подтверждён на 300", func() bool {
		req, conf := e.channel(e.admin, "GH-01", "LIGHT_W")
		return req == 300 && conf == 300
	})

	// протечка: авария на сервере, насос отклоняется
	sim.House("GH-01").Model.SetLeak(true)
	eventually(t, "авария LEAK", func() bool {
		var alarms []struct {
			Code string `json:"code"`
		}
		e.want(200, "GET", "/api/alarms?active=true", e.admin, nil, &alarms)
		return len(alarms) == 1 && alarms[0].Code == "LEAK"
	})
	if c := status(send(map[string]any{"channel": "PUMP_IRR", "value": 1}), "REJECTED"); c.Reason == "" {
		t.Fatalf("нет причины отказа: %+v", c)
	}
	if req, conf := e.channel(e.admin, "GH-01", "PUMP_IRR"); req != 0 || conf != 0 {
		t.Fatalf("насос после отказа: requested=%d confirmed=%d", req, conf)
	}
}

func jsonHas(data json.RawMessage, key, want string) bool {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return false
	}
	return m[key] == want
}
