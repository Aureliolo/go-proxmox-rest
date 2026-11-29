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
)

func TestFaultOptions(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Name: "db", Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning)).
		SetAgentResult("ping", struct{}{}).
		SetAgentResult("get-time", 1700000000)

	vm := cl.Client(t).Nodes("pve1").Qemu()
	ag := vm.Agent()
	ctx := t.Context()
	config := "PUT /nodes/{node}/qemu/{vmid}/config"

	// A fault on one agent command leaves the others alone.
	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/ping", fakeapi.WithFaultStatus(http.StatusForbidden))

	var apiErr *proxmox.APIError
	if err := ag.Ping(ctx, 100); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("Ping() error = %v, want a 403", err)
	}

	if _, err := ag.GetTime(ctx, 100); err != nil {
		t.Fatalf("GetTime() should be unaffected: %v", err)
	}

	// A held request takes effect at once, and its answer comes when hold
	// returns.
	cl.ClearFaults()

	var once sync.Once

	held, release := make(chan struct{}), make(chan struct{})
	cl.HoldRequests(config, func(context.Context) {
		once.Do(func() { close(held) })
		<-release
	})

	done := make(chan error, 1)
	go func() { done <- vm.UpdateConfig(ctx, 100, &qemu.Config{Name: "renamed"}) }()

	<-held

	if cfg, err := vm.Config(ctx, 100, nil); err != nil || cfg.Name != "renamed" {
		t.Fatalf("a held request should already hold, got %+v, %v", cfg, err)
	}

	select {
	case err := <-done:
		t.Fatalf("a held request should wait, returned %v", err)
	default:
	}

	close(release)

	if err := <-done; err != nil {
		t.Fatalf("a held request should then answer: %v", err)
	}

	// One whose client gave up is applied all the same, and only its answer
	// is lost.
	cl.HoldRequests(config, func(ctx context.Context) { <-ctx.Done() })

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()

	if err := vm.UpdateConfig(short, 100, &qemu.Config{Name: "lost"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("UpdateConfig() should time out, got %v", err)
	}

	cl.ClearFaults()

	if cfg, err := vm.Config(ctx, 100, nil); err != nil || cfg.Name != "lost" {
		t.Fatalf("a request whose answer was lost should hold, got %+v, %v", cfg, err)
	}
}

// The fault of one agent command wins over the one on the route all of them
// share, and a status outside 400 to 599 or a nil hold panics.
// TestHoldRequestsEndsOnClose closes the cluster while a request is held
// for a hold that waits on its context, and a client that never gives up.
// Close has to return.
func TestHoldRequestsEndsOnClose(t *testing.T) {
	cl := fakeapi.NewCluster(nil, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddVM(100, &qemu.Config{Name: "db"})

	held := make(chan struct{})

	var once sync.Once

	cl.HoldRequests("PUT /nodes/{node}/qemu/{vmid}/config", func(ctx context.Context) {
		once.Do(func() { close(held) })
		<-ctx.Done()
	})

	vm := cl.Client(t).Nodes("pve1").Qemu()
	answered := make(chan error, 1)

	go func() { answered <- vm.UpdateConfig(context.Background(), 100, &qemu.Config{Name: "renamed"}) }()

	<-held

	closed := make(chan struct{})

	go func() {
		cl.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close should end a held request")
	}

	if err := <-answered; err == nil {
		t.Error("a request held until the cluster closed should not be answered")
	}
}

func TestFaultOptionsRefused(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))

	enabled := true
	cl.Node("pve1").AddVM(100, &qemu.Config{Agent: &qemu.Agent{Enabled: &enabled}}, fakeapi.WithStatus(qemu.VMStatusRunning)).
		SetAgentResult("ping", struct{}{})

	ag := cl.Client(t).Nodes("pve1").Qemu().Agent()
	config := "PUT /nodes/{node}/qemu/{vmid}/config"

	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/{command}", fakeapi.WithFaultMessage("shared"))
	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/ping", fakeapi.WithFaultStatus(http.StatusForbidden), fakeapi.WithFaultMessage("specific"))

	var apiErr *proxmox.APIError
	if err := ag.Ping(t.Context(), 100); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden || !strings.Contains(apiErr.Error(), "specific") {
		t.Fatalf("Ping() error = %v, want the fault of its own route", err)
	}

	for name, opt := range map[string]func(){
		"nil hold":   func() { cl.HoldRequests(config, nil) },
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
		SetAgentResult("ping", struct{}{}).
		SetAgentResult("get-time", 1700000000)

	ag := cl.Client(t).Nodes("pve1").Qemu().Agent()
	ctx := t.Context()

	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/agent/{command}", fakeapi.WithFaultMessage("agent down"))

	var apiErr *proxmox.APIError
	if err := ag.Ping(ctx, 100); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || !strings.Contains(apiErr.Error(), "agent down") {
		t.Fatalf("Ping() error = %v, want the injected 500", err)
	}

	cl.ClearFaults()

	if err := ag.Ping(ctx, 100); err != nil {
		t.Fatalf("Ping() after ClearFaults: %v", err)
	}
}
