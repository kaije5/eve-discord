package jobs_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

func noop(context.Context, jobs.JobContext, job.Envelope) error { return nil }

func TestARegistryRefusesATypeRegisteredTwice(t *testing.T) {
	var r jobs.Registry
	r.Register(jobs.Registration{Type: "A", Queue: jobs.Maintenance, Min: 1, Current: 1, Handler: noop})
	r.Register(jobs.Registration{Type: "A", Queue: jobs.Maintenance, Min: 1, Current: 1, Handler: noop})
	if _, err := r.Ready(); err == nil || !strings.Contains(err.Error(), `"A"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestARegistryRefusesBrokenRegistrations(t *testing.T) {
	bad := map[string]jobs.Registration{
		"no type":        {Queue: jobs.Maintenance, Min: 1, Current: 1, Handler: noop},
		"no handler":     {Type: "A", Queue: jobs.Maintenance, Min: 1, Current: 1},
		"unknown queue":  {Type: "A", Queue: jobs.Queue("Nowhere"), Min: 1, Current: 1, Handler: noop},
		"min above cur":  {Type: "A", Queue: jobs.Maintenance, Min: 3, Current: 2, Handler: noop},
		"version zero":   {Type: "A", Queue: jobs.Maintenance, Min: 0, Current: 1, Handler: noop},
		"negative limit": {Type: "A", Queue: jobs.Maintenance, Min: 1, Current: 1, Handler: noop, Options: jobs.Options{Concurrency: -1}},
	}
	for name, reg := range bad {
		var r jobs.Registry
		r.Register(reg)
		if _, err := r.Ready(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAReadyRegistryKnowsItsTypesSpecsAndQueues(t *testing.T) {
	var r jobs.Registry
	r.Register(jobs.Registration{Type: "B", Queue: jobs.Notifications, Min: 1, Current: 2, Handler: noop, Options: jobs.Options{Timeout: time.Second}})
	r.Register(jobs.Registration{Type: "A", Queue: jobs.MarketOrders, Min: 1, Current: 1, Handler: noop})
	r.Register(jobs.Registration{Type: "C", Queue: jobs.Notifications, Min: 1, Current: 1, Handler: noop})
	ready, err := r.Ready()
	if err != nil {
		t.Fatal(err)
	}
	got := ready.Queues()
	if len(got) != 2 || got[0] != jobs.MarketOrders || got[1] != jobs.Notifications {
		t.Fatalf("queues %v, want them in queue order without repeats", got)
	}
	specs := ready.Specs()
	if s := specs["B"]; s.Min != 1 || s.Current != 2 || s.Queue != "Notifications" {
		t.Fatalf("spec %+v", s)
	}
	if _, ok := ready.Lookup("missing"); ok {
		t.Fatal("found an unregistered type")
	}
	reg, ok := ready.Lookup("B")
	if !ok || reg.Options.Timeout != time.Second {
		t.Fatalf("%+v %v", reg, ok)
	}
}

func TestAnEmptyRegistryIsReadyAndHasNoQueues(t *testing.T) {
	var r jobs.Registry
	ready, err := r.Ready()
	if err != nil || len(ready.Queues()) != 0 {
		t.Fatalf("%v %v", ready, err)
	}
}
