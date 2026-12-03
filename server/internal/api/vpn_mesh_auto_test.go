package api

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"
)

func TestMeshMemberNeedsRepair(t *testing.T) {
	now := int64(1800000000000)
	cases := []struct {
		name        string
		exists      bool
		state       string
		lastSeen    int64
		pendingTask bool
		lastTaskAt  int64
		force       bool
		want        bool
	}{
		{name: "up fresh skip", exists: true, state: "up", lastSeen: now - 10_000, want: false},
		{name: "up stale repair", exists: true, state: "up", lastSeen: now - 120_000, want: true},
		{name: "down repair", exists: true, state: "down", lastSeen: now - 1000, want: true},
		{name: "zero last_seen repair", exists: true, state: "down", lastSeen: 0, want: true},
		{name: "no member repair", exists: false, want: true},
		{name: "pending task skip", exists: true, state: "pending", pendingTask: true, want: false},
		{name: "recent task cooldown", exists: true, state: "down", lastTaskAt: now - 60_000, want: false},
		{name: "old failed task retry", exists: true, state: "down", lastTaskAt: now - 6*60_000, want: true},
		{name: "force bypass fresh/cooldown", exists: true, state: "up", lastSeen: now - 1000,
			lastTaskAt: now - 1000, force: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := meshMemberNeedsRepair(tc.exists, tc.state, tc.lastSeen, now, tc.pendingTask, tc.lastTaskAt, tc.force)
			if got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestMeshDisplayStateAndHeartbeat(t *testing.T) {
	now := int64(1800000000000)
	if got := meshDisplayState("up", now-1000, now-1000, now, "online"); got != "up" {
		t.Fatalf("fresh online mesh = %q", got)
	}
	if got := meshDisplayState("up", now-1000, now-1000, now, "offline"); got != "down" {
		t.Fatalf("agent offline should down: %q", got)
	}
	if got := meshDisplayState("up", now-120_000, now-1000, now, "online"); got != "down" {
		t.Fatalf("stale mesh should down: %q", got)
	}
	if got := meshDisplayState("down", now-1000, now-1000, now, "online"); got != "down" {
		t.Fatalf("self-reported down should keep down: %q", got)
	}
	if got := meshHeartbeatState("down"); got != "down" {
		t.Fatalf("heartbeat down = %q", got)
	}
	if got := meshHeartbeatState("up"); got != "up" || meshHeartbeatState("") != "up" {
		t.Fatal("heartbeat up/empty 应 up")
	}
}

func TestCronMeshRepairSelectsDownOnline(t *testing.T) {
	oldHook := meshAutoRepairHook
	var queued []int64
	meshAutoRepairHook = func(h *handlers, ctx context.Context, srv *agentServer) {
		queued = append(queued, srv.ID)
	}
	t.Cleanup(func() { meshAutoRepairHook = oldHook })

	fdb, db := newFakeDB(t)
	now := int64(1800000000000)
	fdb.onQuery = func(q string, args []driver.Value) (driver.Rows, error) {
		if strings.Contains(q, "FROM servers s") {
			return fakeRowsSet([]string{"id", "name", "state", "last_seen", "mesh_ip4"},
				// 新鲜 up：跳过
				[]driver.Value{int64(1), "fresh", "up", now - 10_000, "10.99.0.20"},
				// down：重装
				[]driver.Value{int64(2), "down", "down", now - 1000, "10.99.0.21"},
				// 无成员：重装
				[]driver.Value{int64(3), "new", "", int64(0), ""},
				// up 但 last_seen 过期：重装
				[]driver.Value{int64(4), "stale", "up", now - 120_000, "10.99.0.22"},
				// pending：重装（是否有任务由 autoMesh 内部判断）
				[]driver.Value{int64(5), "pending", "pending", int64(0), "10.99.0.23"},
			), nil
		}
		return &fakeRows{}, nil
	}
	fdb.onExec = func(q string, args []driver.Value) (driver.Result, error) { return fakeResult(1, 0), nil }
	h := &handlers{db: db, log: testLogger()}
	h.settings = map[string]string{
		"agent_mesh_enabled":   "1",
		"agent_mesh_repair_at": "0",
	}
	h.settingsAt = time.Now()
	h.cronMeshRepair(context.Background(), now)
	want := []int64{2, 3, 4, 5}
	if len(queued) != len(want) {
		t.Fatalf("queued = %v，期望 %v", queued, want)
	}
	for i := range want {
		if queued[i] != want[i] {
			t.Fatalf("queued = %v，期望 %v", queued, want)
		}
	}
}

func TestCronMeshRepairDisabled(t *testing.T) {
	oldHook := meshAutoRepairHook
	var called int
	meshAutoRepairHook = func(h *handlers, ctx context.Context, srv *agentServer) { called++ }
	t.Cleanup(func() { meshAutoRepairHook = oldHook })
	_, db := newFakeDB(t)
	h := &handlers{db: db, log: testLogger()}
	h.settings = map[string]string{"agent_mesh_enabled": "0"}
	h.settingsAt = time.Now()
	h.cronMeshRepair(context.Background(), 1800000000000)
	if called != 0 {
		t.Fatal("组网关闭时不应自动重装")
	}
}
