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
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
)

// snapshotSkipKeys are the config keys a snapshot does not copy from the
// guest, as Proxmox's __snapshot_copy_config leaves them out, besides the
// unused drives matched by unusedPattern.
var snapshotSkipKeys = map[string]bool{
	"snapshots": true, "snapstate": true, "snaptime": true, "vmstate": true,
	"lock": true, "digest": true, "description": true,
}

var unusedPattern = regexp.MustCompile(`^unused\d+$`)

// snapshotNamePattern is Proxmox's pve-configid format, which a snapshot
// name must match, with its limit of 40 characters (the snapname parameter
// of POST .../snapshot in qemu-server's API2/Qemu.pm).
var snapshotNamePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]+$`)

const maxSnapshotName = 40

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

// snapshotNameError returns the error message and HTTP status with which
// Proxmox refuses name as a new snapshot's, or "" if it takes it.
func snapshotNameError(name string) (string, int) {
	switch {
	case !snapshotNamePattern.MatchString(name):
		return fmt.Sprintf("invalid format - invalid configuration ID '%s'", name), http.StatusBadRequest
	case len(name) > maxSnapshotName:
		return fmt.Sprintf("value may only be %d characters long", maxSnapshotName), http.StatusBadRequest
	case name == "current" || strings.EqualFold(name, "pending"):
		return fmt.Sprintf("unable to use snapshot name '%s' (reserved name)", strings.ToLower(name)), http.StatusInternalServerError
	}

	return "", 0
}

// writeSnapshotNameError refuses an invalid snapshot name the way Proxmox
// does, with the error on the snapname parameter, and reports whether it did.
func writeSnapshotNameError(w http.ResponseWriter, name string) bool {
	msg, status := snapshotNameError(name)

	switch status {
	case 0:
		return false
	case http.StatusBadRequest:
		writeError(w, status, "parameter verification failed", map[string]string{"snapname": msg})
	default:
		writeError(w, status, msg, nil)
	}

	return true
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

// lockError returns the error with which Proxmox refuses a change to a
// guest that holds a lock (check_lock in the guest config module), nil if
// vm holds none. Called with state.mu held.
func lockError(vm *vmState) error {
	if lock := vm.cfg["lock"]; lock != "" {
		return fmt.Errorf("VM is locked (%s)", lock)
	}

	return nil
}

// skippableLockError is lockError for a request that may carry skiplock, the
// root-only option that ignores a lock. Called with state.mu held.
func skippableLockError(vm *vmState, query url.Values) error {
	if skip, _ := strconv.ParseBool(query.Get("skiplock")); skip {
		return nil
	}

	return lockError(vm)
}

// abortSnapshot returns the undo of a snapshot create that took the
// guest's lock. When snapshot_create fails, Proxmox deletes the snapshot
// and removes the lock, and so does Fail. A killed worker, which Stop
// models, leaves both. A failed snapshot delete keeps its lock, as
// snapshot_delete removes it only in its final config cleanup, so delete
// has no undo. A request that took no lock has no snapshot to undo.
func abortSnapshot(n *nodeState, vm *vmState, snap *snapshotState) func() {
	if snap == nil {
		return nil
	}

	return func() {
		n.cs.mu.Lock()
		defer n.cs.mu.Unlock()

		vm.snapshots = slices.DeleteFunc(vm.snapshots, func(o *snapshotState) bool { return o == snap })
		delete(vm.cfg, "lock")
	}
}

// handleQemuSnapshotList backs GET /nodes/{node}/qemu/{vmid}/snapshot:
// the snapshots, then the "current" entry. Proxmox lists the snapshots in
// no set order, so a caller should not rely on the order this one does.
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
// A name Proxmox refuses, one that is not a valid configuration ID or is
// reserved, fails the request. The task fails for a template, a locked
// guest or a name in use. Otherwise the request takes the guest's
// "snapshot" lock, copies its config, drives included, as it is then, and
// lists the snapshot in the "prepare" state until the task ends. A task a
// test fails removes the snapshot and the lock. It models neither vmstate
// nor a parent or description.
func handleQemuSnapshotCreate(w http.ResponseWriter, r *http.Request, n *nodeState) {
	vm := snapshotGuest(w, r, n)
	if vm == nil {
		return
	}

	name := r.URL.Query().Get("snapname")
	if writeSnapshotNameError(w, name) {
		return
	}

	n.cs.mu.Lock()

	var snap *snapshotState

	err := prepareSnapshot(vm, name)
	if err == nil {
		snap = &snapshotState{name: name, snaptime: time.Now().Unix(), cfg: snapshotConfig(vm.cfg), snapstate: "prepare"}
		vm.snapshots = append(vm.snapshots, snap)
		vm.cfg["lock"] = "snapshot"
	}

	n.cs.mu.Unlock()

	upid := n.cs.startTaskWithUndo(r.Context(), n.name, "qmsnapshot", strconv.Itoa(vm.vmid), func() error {
		if err != nil {
			return err
		}

		n.cs.mu.Lock()
		defer n.cs.mu.Unlock()

		// A Fail that ended the task first has removed the snapshot.
		if !slices.Contains(vm.snapshots, snap) {
			return errors.New("snapshot was removed")
		}

		snap.snapstate = ""
		delete(vm.cfg, "lock")

		return nil
	}, abortSnapshot(n, vm, snap))

	writeData(w, upid)
}

// prepareSnapshot returns why Proxmox refuses a snapshot called name of vm.
// Called with state.mu held.
func prepareSnapshot(vm *vmState, name string) error {
	if vm.cfg["template"] == "1" {
		return errors.New("you can't take a snapshot if it's a template")
	}

	if err := lockError(vm); err != nil {
		return err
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
// snapshot that does not exist, a template or a locked guest, force or not,
// and otherwise holds the "snapshot-delete" lock until it ends. A task a test
// fails keeps the lock and the snapshot, as Proxmox does. Storage-side
// snapshots are not modeled, so force changes nothing.
func handleQemuSnapshotDelete(w http.ResponseWriter, r *http.Request, n *nodeState) {
	vm := snapshotGuest(w, r, n)
	if vm == nil {
		return
	}

	name := r.PathValue("snapname")

	n.cs.mu.Lock()

	s := findSnapshot(vm, name)

	var err error

	switch {
	case s == nil:
		err = fmt.Errorf("snapshot '%s' does not exist", name)
	case vm.cfg["template"] == "1":
		err = errors.New("you can't delete a snapshot if vm is a template")
	case lockError(vm) != nil:
		err = lockError(vm)
	default:
		vm.cfg["lock"] = "snapshot-delete"
		s.snapstate = "delete"
	}

	n.cs.mu.Unlock()

	upid := n.cs.startTask(r.Context(), n.name, "qmdelsnapshot", strconv.Itoa(vm.vmid), func() error {
		if err != nil {
			return err
		}

		n.cs.mu.Lock()
		defer n.cs.mu.Unlock()

		delete(vm.cfg, "lock")
		vm.snapshots = slices.DeleteFunc(vm.snapshots, func(o *snapshotState) bool { return o == s })

		return nil
	})

	writeData(w, upid)
}
