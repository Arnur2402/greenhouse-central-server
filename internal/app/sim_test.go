package app

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"central-server/internal/simulator"
	"central-server/internal/storage"
	"central-server/pkg/protocol"
)

// Симулятор против настоящего сервера: регистрация, ONLINE, телеметрия, обрыв и досылка.
func TestSimulatorEndToEnd(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sim, err := simulator.New(ctx, simulator.Config{
		ServerURL: e.srv.URL, Count: 3, UIDPrefix: "GH-", TimeScale: 60,
		Interval: 100 * time.Millisecond, Seed: 1,
		Provision: true, AdminLogin: "admin", AdminPassword: testAdminPassword,
	}, log)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { sim.Run(ctx); close(done) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("симулятор не остановился")
		}
	}()

	uids := []string{"GH-01", "GH-02", "GH-03"}
	eventually(t, "все теплицы ONLINE и шлют телеметрию", func() bool {
		for _, uid := range uids {
			if e.deviceStatus(uid) != storage.StatusOnline || e.telemetryCount(uid) < 3 {
				return false
			}
		}
		return true
	})
	dev, _ := e.app.Store.GetDevice(ctx, "GH-01")
	if dev.Mode != protocol.ModeAuto || dev.SWVersion == "" {
		t.Fatalf("состояние теплицы не дошло: %+v", dev)
	}
	if ch, _ := e.app.Store.ChannelStates(ctx, "GH-01"); len(ch) != len(protocol.Channels) {
		t.Fatalf("каналы = %+v", ch)
	}

	// обрыв связи одной теплицы
	h := sim.House("GH-02")
	t0 := storage.NowMS()
	h.Link.ForceOffline(0)
	offlineAlarms := func() int {
		list, _ := e.app.Store.ListAlarms(ctx, storage.AlarmFilter{ActiveOnly: true, UIDs: []string{"GH-02"}})
		n := 0
		for _, a := range list {
			if a.Code == protocol.AlarmDeviceOffline {
				n++
			}
		}
		return n
	}
	eventually(t, "GH-02 OFFLINE + авария", func() bool {
		return e.deviceStatus("GH-02") == storage.StatusOffline && offlineAlarms() == 1
	})
	if e.deviceStatus("GH-01") != storage.StatusOnline {
		t.Fatal("остальные теплицы должны оставаться ONLINE")
	}
	time.Sleep(300 * time.Millisecond)
	t1 := storage.NowMS()
	if _, buffered, _ := h.Link.Status(); buffered == 0 {
		t.Fatal("во время обрыва сообщения должны копиться")
	}
	before := e.telemetryCount("GH-02")

	// восстановление: ONLINE, авария закрыта, пропущенное дослано
	h.Link.Online()
	eventually(t, "GH-02 снова ONLINE, очередь пуста", func() bool {
		_, buffered, _ := h.Link.Status()
		return e.deviceStatus("GH-02") == storage.StatusOnline && offlineAlarms() == 0 && buffered <= 2
	})
	gap, err := e.app.Store.CountTelemetry(ctx, "GH-02", t0+150, t1-50)
	if err != nil {
		t.Fatal(err)
	}
	if gap < 3 {
		t.Fatalf("данные за время обрыва не досланы: кадров за период %d (всего было %d)", gap, before)
	}
	// дубликатов нет: число строк равно числу разных seq
	var rows, distinct int
	if err := e.app.Store.RawDB().QueryRow(
		`SELECT COUNT(*), COUNT(DISTINCT seq) FROM telemetry WHERE device_uid = 'GH-02'`).Scan(&rows, &distinct); err != nil {
		t.Fatal(err)
	}
	if rows != distinct {
		t.Fatalf("дубликаты телеметрии: строк %d, разных seq %d", rows, distinct)
	}
}
