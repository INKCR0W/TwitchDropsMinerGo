package app

import (
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"
)

func TestUpdateObservationHeartbeatTriggersPeriodicSave(t *testing.T) {
	t.Parallel()

	store := &countingStateStore{}
	application, err := New(Options{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateStore: store,
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	observation := Observation{
		Healthy:   true,
		Heartbeat: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC),
		Schedule:  ScheduleStatus{Channels: []ChannelStatus{{ID: 1, Login: "one", Stream: &StreamStatus{Viewers: 100}}}},
	}
	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}
	saved := store.saveCount

	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}
	if store.saveCount != saved {
		t.Fatal("同一分钟内容不变不应重复落盘")
	}

	observation.Schedule.Channels[0].Stream.Viewers = 200
	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}
	if store.saveCount != saved {
		t.Fatal("只有观众数变化时不应立即落盘")
	}

	observation.Heartbeat = observation.Heartbeat.Add(time.Minute)
	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}
	if store.saveCount != saved+1 {
		t.Fatal("心跳跨分钟应触发一次落盘")
	}
	if viewers := application.RuntimeState().Schedule.Channels[0].Stream.Viewers; viewers != 200 {
		t.Fatalf("落盘时应带上最新的观众数: %d", viewers)
	}
}

func TestRuntimeStateEqualComparesTimeInstants(t *testing.T) {
	t.Parallel()

	fields := []struct {
		name string
		set  func(*RuntimeState, time.Time)
	}{
		{"LastStartedAt", func(s *RuntimeState, stamp time.Time) { s.LastStartedAt = stamp }},
		{"LastStoppedAt", func(s *RuntimeState, stamp time.Time) { s.LastStoppedAt = stamp }},
		{"HeartbeatAt", func(s *RuntimeState, stamp time.Time) { s.HeartbeatAt = stamp }},
		{"LastProgressAt", func(s *RuntimeState, stamp time.Time) { s.Schedule.LastProgressAt = stamp }},
		{"ErrorSince", func(s *RuntimeState, stamp time.Time) { s.Schedule.ErrorSince = stamp }},
	}
	stamp := time.Now()
	variants := []struct {
		name    string
		current time.Time
		next    time.Time
		equal   bool
	}{
		{"timezone", stamp.UTC(), stamp.In(time.FixedZone("UTC+8", 8*60*60)), true},
		{"monotonic", stamp, stamp.Round(0), true},
		{"changed", stamp, stamp.Add(time.Nanosecond), false},
		{"cleared", stamp, time.Time{}, false},
	}
	for _, field := range fields {
		for _, variant := range variants {
			t.Run(field.name+"/"+variant.name, func(t *testing.T) {
				current := DefaultRuntimeState()
				current.Schedule.Channels = []ChannelStatus{{ID: 1, Stream: &StreamStatus{Title: "Live"}}}
				current.Schedule.ActiveDrop = &DropStatus{ID: "drop"}
				next := current.clone()
				field.set(&current, variant.current)
				field.set(&next, variant.next)
				beforeCurrent, beforeNext := current.clone(), next.clone()
				if got := runtimeStateEqual(current, next); got != variant.equal {
					t.Fatalf("runtimeStateEqual = %v, want %v", got, variant.equal)
				}
				if !reflect.DeepEqual(current, beforeCurrent) || !reflect.DeepEqual(next, beforeNext) {
					t.Fatal("状态比较不应修改输入")
				}
			})
		}
	}
	current, next := DefaultRuntimeState(), DefaultRuntimeState()
	next.UpdatedAt = stamp
	if !runtimeStateEqual(current, next) {
		t.Fatal("UpdatedAt 不应参与状态比较")
	}
}

func TestUpdateObservationTimeRepresentationDoesNotSave(t *testing.T) {
	t.Parallel()

	fields := []struct {
		name string
		set  func(*Observation, time.Time)
	}{
		{"Heartbeat", func(o *Observation, stamp time.Time) { o.Heartbeat = stamp }},
		{"LastProgressAt", func(o *Observation, stamp time.Time) { o.Schedule.LastProgressAt = stamp }},
		{"ErrorSince", func(o *Observation, stamp time.Time) { o.Schedule.ErrorSince = stamp }},
	}
	for _, field := range fields {
		t.Run(field.name, func(t *testing.T) {
			store := &countingStateStore{}
			application, err := New(Options{StateStore: store})
			if err != nil {
				t.Fatalf("New 返回错误: %v", err)
			}
			stamp := time.Now()
			observation := Observation{Healthy: true}
			field.set(&observation, stamp)
			if err := application.UpdateObservation(observation); err != nil {
				t.Fatalf("UpdateObservation 返回错误: %v", err)
			}
			saved := store.saveCount
			for _, equivalent := range []time.Time{stamp.Round(0), stamp.UTC(), stamp.In(time.FixedZone("UTC+8", 8*60*60))} {
				field.set(&observation, equivalent)
				if err := application.UpdateObservation(observation); err != nil {
					t.Fatalf("UpdateObservation 返回错误: %v", err)
				}
				if store.saveCount != saved {
					t.Fatal("同一时刻的表示变化不应触发落盘")
				}
			}
			field.set(&observation, stamp.Add(time.Minute))
			if err := application.UpdateObservation(observation); err != nil {
				t.Fatalf("UpdateObservation 返回错误: %v", err)
			}
			if store.saveCount != saved+1 {
				t.Fatal("时间变化应触发一次落盘")
			}
		})
	}
}
