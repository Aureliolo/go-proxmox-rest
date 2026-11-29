/*
Copyright 2026 Proxmox Community.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package fakeapi_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	proxmox "github.com/sergelogvinov/go-proxmox-rest"
	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu/agent"
)

func TestAgentCommand(t *testing.T) {
	enabled, disabled := true, false

	tests := []struct {
		name        string
		cfg         *qemu.Config
		status      qemu.VMStatus
		seed        func(vm *fakeapi.VM)
		wantStatus  int
		wantMessage string
	}{
		{
			name:   "seeded result",
			cfg:    &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}},
			status: qemu.VMStatusRunning,
			seed:   func(vm *fakeapi.VM) { vm.SetAgentResult("get-host-name", agent.HostnameInfo{Hostname: "vm100"}) },
		},
		{
			name:        "unseeded command",
			cfg:         &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}},
			status:      qemu.VMStatusRunning,
			seed:        func(*fakeapi.VM) {},
			wantStatus:  http.StatusInternalServerError,
			wantMessage: "no agent result seeded",
		},
		{
			name:        "guest stopped",
			cfg:         &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}},
			status:      qemu.VMStatusStopped,
			seed:        func(vm *fakeapi.VM) { vm.SetAgentResult("get-host-name", agent.HostnameInfo{}) },
			wantStatus:  http.StatusInternalServerError,
			wantMessage: "VM 100 is not running",
		},
		{
			name:        "agent disabled",
			cfg:         &qemu.Config{Agent: &qemu.Agent{Enabled: &disabled}},
			status:      qemu.VMStatusRunning,
			seed:        func(vm *fakeapi.VM) { vm.SetAgentResult("get-host-name", agent.HostnameInfo{}) },
			wantStatus:  http.StatusInternalServerError,
			wantMessage: "No QEMU guest agent configured",
		},
		{
			name:        "agent not configured",
			cfg:         &qemu.Config{},
			status:      qemu.VMStatusRunning,
			seed:        func(vm *fakeapi.VM) { vm.SetAgentResult("get-host-name", agent.HostnameInfo{}) },
			wantStatus:  http.StatusInternalServerError,
			wantMessage: "No QEMU guest agent configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
			tt.seed(cl.Node("pve1").AddVM(100, tt.cfg, fakeapi.WithStatus(tt.status)))

			got, err := cl.Client(t).Nodes("pve1").Qemu().Agent().GetHostname(t.Context(), 100)

			if tt.wantStatus == 0 {
				if err != nil {
					t.Fatalf("GetHostname() error = %v", err)
				}
				if got.Hostname != "vm100" {
					t.Errorf("Hostname = %q, want %q", got.Hostname, "vm100")
				}
				return
			}

			var apiErr *proxmox.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error = %v, want an *APIError", err)
			}
			if apiErr.StatusCode != tt.wantStatus || !strings.Contains(apiErr.Message, tt.wantMessage) {
				t.Errorf("APIError = %d %q, want %d containing %q", apiErr.StatusCode, apiErr.Message, tt.wantStatus, tt.wantMessage)
			}
		})
	}
}

func TestAgentCommandUnknownVM(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	if err := cl.Client(t).Nodes("pve1").Qemu().Agent().Ping(t.Context(), 999); !proxmox.IsNotFound(err) {
		t.Fatalf("Ping() error = %v, want IsNotFound", err)
	}
}

func TestFailAgentCommand(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning)).
		FailAgentCommand("fsfreeze-freeze", "GenericError", "Permission denied")

	_, err := cl.Client(t).Nodes("pve1").Qemu().Agent().FSFreezeFreeze(t.Context(), 100)

	var guestErr *agent.GuestError
	if !errors.As(err, &guestErr) {
		t.Fatalf("FSFreezeFreeze() error = %v, want a *GuestError", err)
	}
	if guestErr.Class != "GenericError" || guestErr.Desc != "Permission denied" {
		t.Errorf("GuestError = %+v, want GenericError: Permission denied", guestErr)
	}
}

func TestAgentFreezeState(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning)).
		SetAgentResult("get-time", 1700000000).
		SetAgentResult("ping", struct{}{})

	c := cl.Client(t).Nodes("pve1").Qemu()
	ag := c.Agent()
	ctx := t.Context()

	if n, err := ag.FSFreezeFreeze(ctx, 100); err != nil || n != 1 {
		t.Fatalf("FSFreezeFreeze() = %d, %v, want 1 frozen filesystem", n, err)
	}

	if s, err := ag.FSFreezeStatus(ctx, 100); err != nil || s != agent.FSFreezeStateFrozen {
		t.Fatalf("FSFreezeStatus() = %q, %v, want frozen", s, err)
	}

	// qemu-ga disables every command but status, thaw, info and ping while
	// frozen, a second freeze included.
	for name, call := range map[string]func() error{
		"get-time":        func() error { _, err := ag.GetTime(ctx, 100); return err },
		"fsfreeze-freeze": func() error { _, err := ag.FSFreezeFreeze(ctx, 100); return err },
	} {
		var guestErr *agent.GuestError
		if err := call(); !errors.As(err, &guestErr) || guestErr.Class != "CommandNotFound" || !strings.Contains(guestErr.Desc, "frozen state") {
			t.Fatalf("%s while frozen: error = %v, want a CommandNotFound guest error", name, err)
		}
	}

	if err := ag.Ping(ctx, 100); err != nil {
		t.Fatalf("Ping() should run while frozen, got %v", err)
	}

	if n, err := ag.FSFreezeThaw(ctx, 100); err != nil || n != 1 {
		t.Fatalf("FSFreezeThaw() = %d, %v, want 1 thawed filesystem", n, err)
	}

	if n, err := ag.FSFreezeThaw(ctx, 100); err != nil || n != 0 {
		t.Fatalf("FSFreezeThaw() on a thawed guest = %d, %v, want 0", n, err)
	}

	if got, err := ag.GetTime(ctx, 100); err != nil || got != 1700000000 {
		t.Fatalf("GetTime() after the thaw = %d, %v", got, err)
	}

	// A guest that stops and starts runs a fresh agent, which is thawed.
	if n, err := ag.FSFreezeFreeze(ctx, 100); err != nil || n != 1 {
		t.Fatalf("FSFreezeFreeze() = %d, %v, want 1 frozen filesystem", n, err)
	}

	tk, err := c.Stop(ctx, 100, nil)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("stop: %v", err)
	}

	tk, err = c.Start(ctx, 100, nil)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("start: %v", err)
	}

	if s, err := ag.FSFreezeStatus(ctx, 100); err != nil || s != agent.FSFreezeStateThawed {
		t.Fatalf("FSFreezeStatus() after a restart = %q, %v, want thawed", s, err)
	}
}

func TestFailAgentCommandKeepsThawed(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning)).
		FailAgentCommand("fsfreeze-freeze", "GenericError", "Permission denied")

	ag := cl.Client(t).Nodes("pve1").Qemu().Agent()

	if _, err := ag.FSFreezeFreeze(t.Context(), 100); err == nil {
		t.Fatal("FSFreezeFreeze() should fail as seeded")
	}

	if s, err := ag.FSFreezeStatus(t.Context(), 100); err != nil || s != agent.FSFreezeStateThawed {
		t.Fatalf("a failed freeze should leave the guest thawed, got %q, %v", s, err)
	}
}

func TestFaultOptions(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning))

	ag := cl.Client(t).Nodes("pve1").Qemu().Agent()
	ctx := t.Context()
	freeze := "POST /nodes/{node}/qemu/{vmid}/agent/fsfreeze-freeze"

	// A fault on one agent command leaves the others alone.
	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/fsfreeze-thaw", fakeapi.WithFaultStatus(http.StatusForbidden))

	var apiErr *proxmox.APIError
	if _, err := ag.FSFreezeThaw(ctx, 100); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("thaw: error = %v, want a 403", err)
	}

	if _, err := ag.FSFreezeFreeze(ctx, 100); err != nil {
		t.Fatalf("FSFreezeFreeze() should be unaffected: %v", err)
	}

	// A delayed request takes effect at once, and its answer comes when
	// wait returns.
	cl.ClearFaults()

	if _, err := ag.FSFreezeThaw(ctx, 100); err != nil {
		t.Fatalf("thaw: %v", err)
	}

	var once sync.Once

	held, release := make(chan struct{}), make(chan struct{})
	cl.FailRequests(freeze, fakeapi.AsDelay(func(context.Context) {
		once.Do(func() { close(held) })
		<-release
	}))

	done := make(chan error, 1)
	go func() {
		_, err := ag.FSFreezeFreeze(ctx, 100)
		done <- err
	}()

	<-held

	if s, err := ag.FSFreezeStatus(ctx, 100); err != nil || s != agent.FSFreezeStateFrozen {
		t.Fatalf("a delayed freeze should already hold, got %q, %v", s, err)
	}

	select {
	case err := <-done:
		t.Fatalf("a delayed request should wait, returned %v", err)
	default:
	}

	close(release)

	if err := <-done; err != nil {
		t.Fatalf("a delayed request should then answer: %v", err)
	}

	// One whose client gave up is applied all the same, and only its answer
	// is lost.
	if _, err := ag.FSFreezeThaw(ctx, 100); err != nil {
		t.Fatalf("thaw: %v", err)
	}

	cl.FailRequests(freeze, fakeapi.AsDelay(func(ctx context.Context) { <-ctx.Done() }))

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()

	if _, err := ag.FSFreezeFreeze(short, 100); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FSFreezeFreeze() should time out, got %v", err)
	}

	cl.ClearFaults()

	if s, err := ag.FSFreezeStatus(ctx, 100); err != nil || s != agent.FSFreezeStateFrozen {
		t.Fatalf("a freeze whose answer was lost should hold, got %q, %v", s, err)
	}
}

// The fault of one agent command wins over the one on the route all of them
// share, and an option that has no meaning is refused at once.
func TestFaultOptionsRefused(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning)).
		SetAgentResult("ping", struct{}{})

	ag := cl.Client(t).Nodes("pve1").Qemu().Agent()

	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/{command}", fakeapi.WithFaultMessage("shared"))
	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/ping", fakeapi.WithFaultStatus(http.StatusForbidden), fakeapi.WithFaultMessage("specific"))

	var apiErr *proxmox.APIError
	if err := ag.Ping(t.Context(), 100); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden || !strings.Contains(apiErr.Error(), "specific") {
		t.Fatalf("Ping() error = %v, want the fault of its own route", err)
	}

	for name, opt := range map[string]func(){
		"nil wait":   func() { fakeapi.AsDelay(nil) },
		"status 0":   func() { fakeapi.WithFaultStatus(0) },
		"status 200": func() { fakeapi.WithFaultStatus(http.StatusOK) },
		"status 600": func() { fakeapi.WithFaultStatus(600) },
		"status -1":  func() { fakeapi.WithFaultStatus(-1) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s should panic", name)
				}
			}()

			opt()
		}()
	}
}

// A fault on the route every agent command shares fails each command, as it
// did before a command could have a route of its own.
func TestFaultSharedAgentRoute(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning)).
		SetAgentResult("ping", struct{}{})

	ag := cl.Client(t).Nodes("pve1").Qemu().Agent()
	ctx := t.Context()

	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/{command}", fakeapi.WithFaultMessage("agent down"))

	var apiErr *proxmox.APIError
	if err := ag.Ping(ctx, 100); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || !strings.Contains(apiErr.Error(), "agent down") {
		t.Fatalf("Ping() error = %v, want the injected 500", err)
	}

	if _, err := ag.FSFreezeFreeze(ctx, 100); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("FSFreezeFreeze() error = %v, want the injected 500", err)
	}

	cl.ClearFaults()

	if err := ag.Ping(ctx, 100); err != nil {
		t.Fatalf("Ping() after ClearFaults: %v", err)
	}
}
