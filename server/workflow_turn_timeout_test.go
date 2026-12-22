package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 长跑测试场景：turn 总时长远超静默上限，但期间陆续有事件，不应被判超时；事件停止后才按静默超时终止。
func TestTurnTimeout_EventsKeepTurnAliveThenIdleFires(t *testing.T) {
	s := newGuardianTestServer(t)
	h := s.workflows
	h.clockTickDur = 5 * time.Millisecond

	taskID, ch := "wf-turn-idle", "u1"
	h.beginChannelLive(taskID, ch, wfRoleDeveloper, ch)
	defer h.endChannelLive(taskID, ch)

	idle := 80 * time.Millisecond
	tCtx, cancel, timedOut := h.withActiveTurnTimeout(context.Background(), taskID, ch, idle, time.Hour)
	defer cancel()

	// 持续 4 倍静默上限的时长，每 20ms 一个事件
	deadline := time.Now().Add(4 * idle)
	for time.Now().Before(deadline) {
		h.touchChannelLive(taskID, ch, "run_command", "go test -race -count=10 ./internal/upstream")
		time.Sleep(20 * time.Millisecond)
		h.touchChannelLive(taskID, ch, "", "")
		time.Sleep(20 * time.Millisecond)
	}
	if timedOut.Load() || tCtx.Err() != nil {
		t.Fatalf("turn with steady events was killed: %q", timedOut.Reason())
	}

	// 停止产出事件后应在静默上限后超时，原因为静默
	waitUntil(t, 2*time.Second, func() bool { return timedOut.Load() && tCtx.Err() != nil })
	if r := timedOut.Reason(); !strings.Contains(r, "没有任何输出或工具事件") {
		t.Fatalf("unexpected idle timeout reason: %q", r)
	}
}

// 持续有事件但永不结束的 turn 由硬上限兜底终止。
func TestTurnTimeout_HardCapFiresDespiteEvents(t *testing.T) {
	s := newGuardianTestServer(t)
	h := s.workflows
	h.clockTickDur = 5 * time.Millisecond

	taskID, ch := "wf-turn-cap", "u1"
	h.beginChannelLive(taskID, ch, wfRoleDeveloper, ch)
	defer h.endChannelLive(taskID, ch)

	tCtx, cancel, timedOut := h.withActiveTurnTimeout(context.Background(), taskID, ch, 100*time.Millisecond, 150*time.Millisecond)
	defer cancel()

	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				h.touchChannelLive(taskID, ch, "", "")
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()
	defer close(stop)

	waitUntil(t, 2*time.Second, func() bool { return timedOut.Load() && tCtx.Err() != nil })
	if r := timedOut.Reason(); !strings.Contains(r, "上限仍未完成") {
		t.Fatalf("unexpected hard cap reason: %q", r)
	}
}

// 静默计时不计入等待人工批权限的时长：批复后从批复时刻重新起算。
func TestTurnTimeout_IdleClockRestartsAfterPermissionWait(t *testing.T) {
	s := newGuardianTestServer(t)
	h := s.workflows
	h.clockTickDur = 5 * time.Millisecond

	taskID, ch := "wf-turn-perm", "u1"
	h.beginChannelLive(taskID, ch, wfRoleDeveloper, ch)
	defer h.endChannelLive(taskID, ch)

	h.mu.Lock()
	h.perms["p1"] = wfPermEntry{taskID: taskID, channel: ch}
	h.mu.Unlock()

	idle := 100 * time.Millisecond
	tCtx, cancel, timedOut := h.withActiveTurnTimeout(context.Background(), taskID, ch, idle, time.Hour)
	defer cancel()
	time.Sleep(3 * idle)

	h.mu.Lock()
	delete(h.perms, "p1")
	h.mu.Unlock()
	released := time.Now()

	time.Sleep(idle / 3)
	if timedOut.Load() || tCtx.Err() != nil {
		t.Fatal("idle timeout counted the permission wait")
	}
	waitUntil(t, 2*time.Second, func() bool { return timedOut.Load() })
	if el := time.Since(released); el < idle-10*time.Millisecond {
		t.Fatalf("idle timeout fired %v after permission release, want >= %v", el, idle)
	}
}
