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

package fakeapi

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
)

// snapshotSkipKeys are the config keys a snapshot does not copy from the
// guest, as Proxmox's __snapshot_copy_config leaves them out, besides the
// unused drives matched by unusedPattern. It keeps parent.
var snapshotSkipKeys = map[string]bool{
	"snapshots": true, "snapstate": true, "snaptime": true, "vmstate": true,
	"lock": true, "digest": true, "description": true,
}

var unusedPattern = regexp.MustCompile(`^unused\d+$`)

// snapshotConfig returns the part of a guest's config a snapshot keeps.
func snapshotConfig(cfg map[string]string) map[string]string {
	out := map[string]string{}

	for k, v := range cfg {
		if !snapshotSkipKeys[k] && !unusedPattern.MatchString(k) {
			out[k] = v
		}
	}

	return out
}

// findSnapshot returns vm's snapshot called name, nil if it has none.
// Called with state.mu held.
func findSnapshot(vm *vmState, name string) *snapshotState {
	i := slices.IndexFunc(vm.snapshots, func(s *snapshotState) bool { return s.name == name })
	if i < 0 {
		return nil
	}

	return vm.snapshots[i]
}

// snapshotGuest resolves the {vmid} of a snapshot route to its guest, or
// writes the error and returns nil.
func snapshotGuest(w http.ResponseWriter, r *http.Request, n *nodeState) *vmState {
	vmid, ok := pathVMID(w, r)
	if !ok {
		return nil
	}

	n.cs.mu.Lock()
	vm := n.guests[vmid]
	n.cs.mu.Unlock()

	if vm == nil {
		notFound(w, "vm")
	}

	return vm
}

// handleQemuSnapshotList backs GET /nodes/{node}/qemu/{vmid}/snapshot:
// every snapshot in the order it was taken, then the "current" entry.
// Proxmox lists them in no set order, so a caller should not rely on it.
func handleQemuSnapshotList(w http.ResponseWriter, r *http.Request, n *nodeState) {
	vm := snapshotGuest(w, r, n)
	if vm == nil {
		return
	}

	n.cs.mu.Lock()
	defer n.cs.mu.Unlock()

	list := make([]qemu.Snapshot, 0, len(vm.snapshots)+1)
	for _, s := range vm.snapshots {
		list = append(list, qemu.Snapshot{
			Name: s.name, SnapTime: s.snaptime, SnapState: s.snapstate,
		})
	}

	list = append(list, qemu.Snapshot{
		Name: "current", Description: "You are here!", Running: vm.status == qemu.VMStatusRunning,
	})

	writeData(w, list)
}

// handleQemuSnapshotCreate backs POST /nodes/{node}/qemu/{vmid}/snapshot.
// It refuses the reserved names "current" and "pending" at once, as Proxmox
// does. The task then fails for a template, a locked guest or a name in
// use, and otherwise holds the guest's "snapshot" lock until it ends,
// copies the guest's config, drives included, and takes the snapshot. It
// models neither vmstate nor a parent or description.
func handleQemuSnapshotCreate(w http.ResponseWriter, r *http.Request, n *nodeState) {
	vm := snapshotGuest(w, r, n)
	if vm == nil {
		return
	}

	name := r.URL.Query().Get("snapname")
	if name == "current" || strings.EqualFold(name, "pending") {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("unable to use snapshot name '%s' (reserved name)", strings.ToLower(name)), nil)
		return
	}

	n.cs.mu.Lock()

	err := prepareSnapshot(vm, name)
	if err == nil {
		vm.cfg["lock"] = "snapshot"
	}

	n.cs.mu.Unlock()

	upid := n.cs.startTask(r.Context(), n.name, "qmsnapshot", strconv.Itoa(vm.vmid), func() error {
		if err != nil {
			return err
		}

		n.cs.mu.Lock()
		defer n.cs.mu.Unlock()

		cfg := snapshotConfig(vm.cfg)
		delete(vm.cfg, "lock")
		vm.snapshots = append(vm.snapshots, &snapshotState{name: name, snaptime: time.Now().Unix(), cfg: cfg})

		return nil
	})

	writeData(w, upid)
}

// prepareSnapshot returns why Proxmox refuses a snapshot called name of vm.
// Called with state.mu held.
func prepareSnapshot(vm *vmState, name string) error {
	if vm.cfg["template"] == "1" {
		return errors.New("you can't take a snapshot if it's a template")
	}

	if lock := vm.cfg["lock"]; lock != "" {
		return fmt.Errorf("VM is locked (%s)", lock)
	}

	if findSnapshot(vm, name) != nil {
		return fmt.Errorf("snapshot name '%s' already used", name)
	}

	return nil
}

// handleQemuSnapshotConfig backs GET
// /nodes/{node}/qemu/{vmid}/snapshot/{snapname}/config: the snapshot's
// config with its snaptime and snapstate.
func handleQemuSnapshotConfig(w http.ResponseWriter, r *http.Request, n *nodeState) {
	vm := snapshotGuest(w, r, n)
	if vm == nil {
		return
	}

	name := r.PathValue("snapname")

	n.cs.mu.Lock()

	s := findSnapshot(vm, name)
	if s == nil {
		n.cs.mu.Unlock()
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("snapshot '%s' does not exist", name), nil)

		return
	}

	out := map[string]any{"snaptime": s.snaptime}
	for k, v := range s.cfg {
		out[k] = v
	}

	if s.snapstate != "" {
		out["snapstate"] = s.snapstate
	}

	n.cs.mu.Unlock()

	writeData(w, out)
}

// handleQemuSnapshotDelete backs DELETE
// /nodes/{node}/qemu/{vmid}/snapshot/{snapname}. The task fails for a
// locked guest or a snapshot that does not exist, force or not. Storage-side
// snapshots are not modeled, so force changes nothing.
func handleQemuSnapshotDelete(w http.ResponseWriter, r *http.Request, n *nodeState) {
	vm := snapshotGuest(w, r, n)
	if vm == nil {
		return
	}

	name := r.PathValue("snapname")

	upid := n.cs.startTask(r.Context(), n.name, "qmdelsnapshot", strconv.Itoa(vm.vmid), func() error {
		n.cs.mu.Lock()
		defer n.cs.mu.Unlock()

		s := findSnapshot(vm, name)
		if s == nil {
			return fmt.Errorf("snapshot '%s' does not exist", name)
		}

		if lock := vm.cfg["lock"]; lock != "" {
			return fmt.Errorf("VM is locked (%s)", lock)
		}

		vm.snapshots = slices.DeleteFunc(vm.snapshots, func(o *snapshotState) bool { return o == s })

		return nil
	})

	writeData(w, upid)
}
