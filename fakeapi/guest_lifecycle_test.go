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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	proxmox "github.com/sergelogvinov/go-proxmox-rest"
	"github.com/sergelogvinov/go-proxmox-rest/cluster"
	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu/firewall"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/storage"
	"github.com/sergelogvinov/go-proxmox-rest/pools"
	"github.com/sergelogvinov/go-proxmox-rest/task"
)

// seedTemplate seeds VM template 100 on pve1 with one disk and a native
// cloud-init drive on local-lvm, one NIC and an SMBIOS UUID.
func seedTemplate(cl *fakeapi.Cluster) {
	template := true
	cl.Node("pve1").AddStorage("local-lvm", "lvmthin",
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:base-100-disk-0", VMID: 100}),
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-100-cloudinit", VMID: 100}))
	cl.Node("pve1").AddStorage("local", "dir")
	cl.Node("pve1").AddVM(100, &qemu.Config{
		Name:     "template",
		Template: &template,
		SCSI:     map[int]qemu.Drive{0: {File: "local-lvm:base-100-disk-0", Size: "10G"}},
		IDE:      map[int]qemu.Drive{0: {File: "local-lvm:vm-100-cloudinit", Media: "cdrom"}},
		Net:      map[int]qemu.Net{0: {Model: "virtio", MACAddr: "AA:BB:CC:DD:EE:FF", Bridge: "vmbr0"}},
		SMBios1:  &qemu.SMBios1{UUID: "11111111-1111-1111-1111-111111111111"},
	})
}

func waitTask(t *testing.T, tk *task.Task, err error) error {
	t.Helper()

	if err != nil {
		t.Fatalf("starting task: %v", err)
	}

	return tk.Wait(context.Background(), &task.WaitOptions{Timeout: 5 * time.Second})
}

func volumes(t *testing.T, c *proxmox.Client, storageID string) []string {
	t.Helper()

	vols, err := c.Nodes("pve1").Storage().Content(storageID).List(context.Background(), nil)
	if err != nil {
		t.Fatalf("listing %s: %v", storageID, err)
	}

	ids := make([]string, len(vols))
	for i, v := range vols {
		ids[i] = v.VolID
	}

	return ids
}

func TestQemuClone(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithPool("karpenter"))
	seedTemplate(cl)

	c := cl.Client(t)
	ctx := context.Background()
	full := true

	tk, err := c.Nodes("pve1").Qemu().Clone(ctx, 100, &qemu.CloneOptions{
		NewID: 101, Name: "node-1", Full: &full, Pool: "karpenter", Storage: "local-lvm",
	})
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("clone: %v", err)
	}

	cfg, err := c.Nodes("pve1").Qemu().Config(ctx, 101, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}

	if cfg.Name != "node-1" || cfg.Template != nil && *cfg.Template {
		t.Fatalf("unexpected clone identity: name=%q template=%v", cfg.Name, cfg.Template)
	}
	if cfg.SCSI[0].File != "local-lvm:vm-101-disk-0" || cfg.SCSI[0].Size != "10G" {
		t.Fatalf("clone disk not copied: %+v", cfg.SCSI[0])
	}
	if cfg.Net[0].MACAddr == "AA:BB:CC:DD:EE:FF" || cfg.Net[0].Bridge != "vmbr0" {
		t.Fatalf("clone NIC should get a new MAC on the same bridge: %+v", cfg.Net[0])
	}
	if cfg.SMBios1 == nil || cfg.SMBios1.UUID == "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("clone should get a new SMBIOS UUID: %+v", cfg.SMBios1)
	}

	if cfg.IDE[0].File != "local-lvm:vm-101-cloudinit" {
		t.Fatalf("clone should get its own cloud-init drive: %+v", cfg.IDE[0])
	}

	if vols := volumes(t, c, "local-lvm"); !slices.Contains(vols, "local-lvm:vm-101-disk-0") ||
		!slices.Contains(vols, "local-lvm:vm-101-cloudinit") {
		t.Fatalf("clone volumes missing: %v", vols)
	}

	pool, err := c.Pools().Get(ctx, "karpenter")
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	if len(pool.Members) != 1 || pool.Members[0].VMID != 101 {
		t.Fatalf("clone should join its pool: %+v", pool.Members)
	}

	resources, err := c.Cluster().Resources().List(ctx, cluster.ListFilter{Type: cluster.ResourceTypeVM})
	if err != nil {
		t.Fatalf("resources: %v", err)
	}
	for _, r := range resources {
		switch r.VMID {
		case 100:
			if r.Template != 1 {
				t.Fatalf("template should be flagged: %+v", r)
			}
		case 101:
			if r.Pool != "karpenter" || r.Template != 0 {
				t.Fatalf("clone resource: %+v", r)
			}
		}
	}

	_, err = c.Nodes("pve1").Qemu().Clone(ctx, 100, &qemu.CloneOptions{NewID: 101, Full: &full})
	if !proxmox.IsUnexpected(err) {
		t.Fatalf("cloning onto an existing vmid should fail, got %v", err)
	}
}

// A full clone copies each disk at its volume's size, as a drive attached
// by its volume alone names no size.
func TestQemuCloneVolumeSize(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddStorage("local-lvm", "lvmthin",
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-100-disk-0", VMID: 100, Size: 2 << 30}),
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-100-disk-1", VMID: 100, Size: 1500}))
	cl.Node("pve1").AddVM(100, &qemu.Config{SCSI: map[int]qemu.Drive{
		0: {File: "local-lvm:vm-100-disk-0"},
		1: {File: "local-lvm:vm-100-disk-1"},
	}})

	c := cl.Client(t)
	full := true

	tk, err := c.Nodes("pve1").Qemu().Clone(context.Background(), 100, &qemu.CloneOptions{NewID: 101, Full: &full})
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("clone: %v", err)
	}

	cfg, err := c.Nodes("pve1").Qemu().Config(context.Background(), 101, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}

	if cfg.SCSI[0].File != "local-lvm:vm-101-disk-0" || cfg.SCSI[0].Size != "2G" {
		t.Fatalf("clone drive should name the copy and its size: %+v", cfg.SCSI[0])
	}

	// A size that is not a whole number of kilobytes stays in bytes.
	if cfg.SCSI[1].Size != "1500" {
		t.Fatalf("a drive of 1500 bytes should say so, got %q", cfg.SCSI[1].Size)
	}

	vols, err := c.Nodes("pve1").Storage().Content("local-lvm").List(context.Background(), nil)
	if err != nil {
		t.Fatalf("content: %v", err)
	}

	if i := slices.IndexFunc(vols, func(v storage.Volume) bool { return v.VolID == "local-lvm:vm-101-disk-0" }); i < 0 || vols[i].Size != 2<<30 {
		t.Fatalf("clone volume should have its source's size: %+v", vols)
	}
}

func TestQemuDelete(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithPool("karpenter"))
	seedTemplate(cl)
	cl.Node("pve1").AddStorage("iso", "dir", fakeapi.WithVolume(storage.Volume{VolID: "iso:iso/seed.iso"}))

	c := cl.Client(t)
	ctx := context.Background()
	full := true
	vm := c.Nodes("pve1").Qemu()

	tk, err := vm.Clone(ctx, 100, &qemu.CloneOptions{NewID: 101, Full: &full, Pool: "karpenter"})
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("clone: %v", err)
	}

	tk, err = vm.AttachISO(ctx, 101, &qemu.AttachISOOptions{Drive: "ide2", Volume: "iso:iso/seed.iso"})
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("attach: %v", err)
	}

	tk, err = vm.Start(ctx, 101, nil)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("start: %v", err)
	}

	if _, err := vm.Delete(ctx, 101, nil); !proxmox.IsUnexpected(err) {
		t.Fatalf("deleting a running VM should fail, got %v", err)
	}

	tk, err = vm.Stop(ctx, 101, nil)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("stop: %v", err)
	}

	tk, err = vm.Delete(ctx, 101, nil)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, err := vm.Config(ctx, 101, nil); !proxmox.IsNotFound(err) {
		t.Fatalf("deleted VM should be gone, got %v", err)
	}
	if vols := volumes(t, c, "local-lvm"); slices.Contains(vols, "local-lvm:vm-101-disk-0") ||
		slices.Contains(vols, "local-lvm:vm-101-cloudinit") {
		t.Fatalf("deleted VM's own disks should be removed: %v", vols)
	}
	if vols := volumes(t, c, "iso"); !slices.Contains(vols, "iso:iso/seed.iso") {
		t.Fatalf("an attached ISO is not the VM's own and should stay: %v", vols)
	}

	pool, err := c.Pools().Get(ctx, "karpenter")
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	if len(pool.Members) != 0 {
		t.Fatalf("deleted VM should leave its pool: %+v", pool.Members)
	}
}

func TestQemuCloneLocked(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	seedTemplate(cl)

	c := cl.Client(t)
	ctx := context.Background()
	vm := c.Nodes("pve1").Qemu()

	if err := vm.UpdateConfig(ctx, 100, &qemu.Config{Lock: "rollback"}); err != nil {
		t.Fatalf("lock: %v", err)
	}

	if _, err := vm.Clone(ctx, 100, &qemu.CloneOptions{NewID: 101}); !proxmox.IsUnexpected(err) || !strings.Contains(err.Error(), "VM is locked (rollback)") {
		t.Fatalf("cloning a locked VM should be refused, got %v", err)
	}

	if _, err := vm.Config(ctx, 101, nil); err == nil {
		t.Fatal("a refused clone should create no VM")
	}
}

func TestQemuDeleteLocked(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddVM(200, &qemu.Config{Name: "db", Lock: "backup"})
	cl.Node("pve1").AddVM(201, &qemu.Config{Name: "paused", Lock: "suspended"})

	vm := cl.Client(t).Nodes("pve1").Qemu()

	// Proxmox refuses inside the task, so the request itself succeeds.
	tk, err := vm.Delete(context.Background(), 200, nil)
	if err := waitTask(t, tk, err); err == nil || !strings.Contains(err.Error(), "VM is locked (backup)") {
		t.Fatalf("deleting a locked VM should fail its task, got %v", err)
	}

	tk, err = vm.Delete(context.Background(), 201, nil)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("a suspended VM can be deleted: %v", err)
	}
}

func TestQemuSnapshots(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddStorage("local-lvm", "lvmthin",
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-200-disk-0", VMID: 200}),
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-200-disk-1", VMID: 200}))
	cl.Node("pve1").AddVM(200, &qemu.Config{
		Name: "db",
		SCSI: map[int]qemu.Drive{
			0: {File: "local-lvm:vm-200-disk-0", Size: "4G"},
			1: {File: "local-lvm:vm-200-disk-1", Size: "8G"},
		},
	}).AddSnapshot("left", &qemu.Config{Name: "db"}, fakeapi.WithSnapshotState("delete"))

	c := cl.Client(t)
	ctx := context.Background()
	vm := c.Nodes("pve1").Qemu()
	snap := vm.Snapshot()
	full := true

	// Proxmox lists the snapshots in no set order, so the test sorts them.
	names := func() []string {
		t.Helper()

		list, err := snap.List(ctx, 200)
		if err != nil {
			t.Fatalf("list: %v", err)
		}

		out := make([]string, len(list))
		for i, s := range list {
			out[i] = s.Name + "/" + s.SnapState
		}

		slices.Sort(out)

		return out
	}

	tk, err := snap.Create(ctx, 200, &qemu.CreateSnapshotOptions{Snapname: "first"})
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	if got := names(); !slices.Equal(got, []string{"current/", "first/", "left/delete"}) {
		t.Fatalf("snapshots: %v", got)
	}

	rec, err := snap.GetConfig(ctx, 200, "first")
	if err != nil {
		t.Fatalf("snapshot config: %v", err)
	}
	if rec.SCSI[1].File != "local-lvm:vm-200-disk-1" || rec.SnapTime == 0 {
		t.Fatalf("snapshot config should hold the drives and the time: %+v", rec)
	}

	if err := vm.UpdateConfig(ctx, 200, &qemu.Config{Lock: "backup"}); err != nil {
		t.Fatalf("lock: %v", err)
	}

	tk, err = snap.Delete(ctx, 200, "first", true)
	if err := waitTask(t, tk, err); err == nil || !strings.Contains(err.Error(), "VM is locked (backup)") {
		t.Fatalf("a locked VM should fail the delete task, also with force, got %v", err)
	}

	if err := vm.UpdateConfig(ctx, 200, &qemu.Config{Delete: []string{"lock", "scsi1"}, Skiplock: true}); err != nil {
		t.Fatalf("unlock and detach: %v", err)
	}

	// A full clone from the snapshot copies the drive the VM no longer has.
	tk, err = vm.Clone(ctx, 200, &qemu.CloneOptions{NewID: 201, Snapname: "first", Full: &full, Storage: "local-lvm"})
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("clone: %v", err)
	}

	cfg, err := vm.Config(ctx, 201, nil)
	if err != nil {
		t.Fatalf("clone config: %v", err)
	}
	if len(cfg.SCSI) != 2 || cfg.SCSI[1].Size != "8G" || !strings.HasPrefix(cfg.SCSI[1].File, "local-lvm:vm-201-disk-") {
		t.Fatalf("clone should copy the snapshot's drives: %+v", cfg.SCSI)
	}

	if _, err := vm.Clone(ctx, 200, &qemu.CloneOptions{NewID: 202, Snapname: "none", Full: &full}); !proxmox.IsUnexpected(err) {
		t.Fatalf("a clone from a missing snapshot should fail, got %v", err)
	}

	tk, err = snap.Delete(ctx, 200, "first", false)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if got := names(); !slices.Equal(got, []string{"current/", "left/delete"}) {
		t.Fatalf("snapshots after the delete: %v", got)
	}

	if _, err := snap.GetConfig(ctx, 200, "first"); !proxmox.IsUnexpected(err) {
		t.Fatalf("a deleted snapshot's config should be gone, got %v", err)
	}

	tk, err = snap.Delete(ctx, 200, "first", false)
	if err := waitTask(t, tk, err); err == nil || !strings.Contains(err.Error(), "snapshot 'first' does not exist") {
		t.Fatalf("deleting a missing snapshot should fail the task, got %v", err)
	}
}

func TestQemuSnapshotCreateRefused(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	isTemplate := true
	cl.Node("pve1").AddVM(200, &qemu.Config{Name: "db", Unused: map[int]string{0: "local-lvm:vm-200-disk-9"}})
	cl.Node("pve1").AddVM(201, &qemu.Config{Name: "base", Template: &isTemplate})

	vm := cl.Client(t).Nodes("pve1").Qemu()
	snap := vm.Snapshot()
	ctx := context.Background()

	create := func(vmid int, name string) error {
		tk, err := snap.Create(ctx, vmid, &qemu.CreateSnapshotOptions{Snapname: name})
		if err != nil {
			return err
		}

		return tk.Wait(ctx, &task.WaitOptions{Timeout: 5 * time.Second})
	}

	// Proxmox checks the name's format before anything else, a 400, and
	// refuses the reserved names with a 500.
	for _, name := range []string{"1abc", "a b", "has/slash", "a", "x" + strings.Repeat("y", 40)} {
		var apiErr *proxmox.APIError
		if err := create(200, name); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("snapshot %q should be refused as a bad name, got %v", name, err)
		}
	}

	for _, name := range []string{"current", "pending", "Pending"} {
		if err := create(200, name); !proxmox.IsUnexpected(err) || !strings.Contains(err.Error(), "reserved name") {
			t.Fatalf("snapshot %q should be refused as reserved, got %v", name, err)
		}
	}

	if err := create(200, "first"); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	if err := create(200, "first"); err == nil || !strings.Contains(err.Error(), "snapshot name 'first' already used") {
		t.Fatalf("a name in use should fail the task, got %v", err)
	}

	if err := create(201, "first"); err == nil || !strings.Contains(err.Error(), "template") {
		t.Fatalf("a template should fail the task, got %v", err)
	}

	if err := vm.UpdateConfig(ctx, 200, &qemu.Config{Lock: "backup"}); err != nil {
		t.Fatalf("lock: %v", err)
	}

	if err := create(200, "second"); err == nil || !strings.Contains(err.Error(), "VM is locked (backup)") {
		t.Fatalf("a locked guest should fail the task, got %v", err)
	}

	// A snapshot copies the config but not the unused drives.
	if err := vm.UpdateConfig(ctx, 200, &qemu.Config{Delete: []string{"lock"}, Skiplock: true}); err != nil {
		t.Fatalf("unlock: %v", err)
	}

	if err := create(200, "third"); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	rec, err := snap.GetConfig(ctx, 200, "third")
	if err != nil {
		t.Fatalf("snapshot config: %v", err)
	}

	if rec.Name != "db" || len(rec.Unused) != 0 {
		t.Fatalf("a snapshot should keep the config but not the unused drives: %+v", rec)
	}
}

// A snapshot holds its guest's lock while the task runs, so a second one
// fails, and a task a test fails gives the lock back.
func TestQemuSnapshotHoldsLock(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithManualTasks())
	cl.Node("pve1").AddVM(200, &qemu.Config{Name: "db"})

	c := cl.Client(t).Nodes("pve1").Qemu()
	ctx := context.Background()
	wait := &task.WaitOptions{Timeout: 5 * time.Second}

	lock := func() string {
		t.Helper()

		cfg, err := c.Config(ctx, 200, nil)
		if err != nil {
			t.Fatalf("config: %v", err)
		}

		return cfg.Lock
	}

	tk, err := c.Snapshot().Create(ctx, 200, &qemu.CreateSnapshotOptions{Snapname: "first"})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	if got := lock(); got != "snapshot" {
		t.Fatalf("the guest should be locked while the snapshot runs, got %q", got)
	}

	second, err := c.Snapshot().Create(ctx, 200, &qemu.CreateSnapshotOptions{Snapname: "second"})
	if err != nil {
		t.Fatalf("second snapshot: %v", err)
	}

	cl.Tasks().Complete(second.UPID())

	if err := second.Wait(ctx, wait); err == nil || !strings.Contains(err.Error(), "VM is locked (snapshot)") {
		t.Fatalf("the second snapshot should fail on the lock, got %v", err)
	}

	cl.Tasks().Fail(tk.UPID(), "snapshot failed")

	if err := tk.Wait(ctx, wait); err == nil {
		t.Fatal("a failed task should report its error")
	}

	if got := lock(); got != "" {
		t.Fatalf("a failed snapshot should give the lock back, got %q", got)
	}

	if list, err := c.Snapshot().List(ctx, 200); err != nil || len(list) != 1 {
		t.Fatalf("a failed snapshot should leave none, got %+v, %v", list, err)
	}

	// Deleting a snapshot takes a lock of its own.
	cl.Node("pve1").VM(200).AddSnapshot("old", &qemu.Config{Name: "db"})

	del, err := c.Snapshot().Delete(ctx, 200, "old", false)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}

	if got := lock(); got != "snapshot-delete" {
		t.Fatalf("the guest should be locked while the delete runs, got %q", got)
	}

	cl.Tasks().Complete(del.UPID())

	if got := lock(); got != "" {
		t.Fatalf("the guest should be unlocked when the delete ends, got %q", got)
	}

	// A delete that fails keeps its lock and its snapshot, which
	// snapshot_delete does until its final config cleanup.
	cl.Node("pve1").VM(200).AddSnapshot("older", &qemu.Config{Name: "db"})

	del, err = c.Snapshot().Delete(ctx, 200, "older", false)
	if err != nil {
		t.Fatalf("second delete: %v", err)
	}

	cl.Tasks().Fail(del.UPID(), "delete failed")

	if got := lock(); got != "snapshot-delete" {
		t.Fatalf("a failed delete should keep its lock, got %q", got)
	}

	if list, err := c.Snapshot().List(ctx, 200); err != nil || len(list) != 2 {
		t.Fatalf("a failed delete should keep its snapshot, got %+v, %v", list, err)
	}
}

// TestQemuSnapshotFailRace fails every snapshot task the moment it is
// listed, as a test that finds the UPID through Running does while the
// controller under test waits on it. A failed snapshot gives its lock back,
// so none of the guests may stay locked and the next round can snapshot
// again. The 20 second context bounds the HTTP calls only. A stuck Fail
// would run into go test's own timeout.
func TestQemuSnapshotFailRace(t *testing.T) {
	const (
		guests = 50
		rounds = 30
	)

	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithManualTasks())
	for i := range guests {
		cl.Node("pve1").AddVM(1000+i, &qemu.Config{Name: "db"})
	}

	c := cl.Client(t).Nodes("pve1").Qemu()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)

	defer cancel()

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			for _, upid := range cl.Tasks().Running() {
				cl.Tasks().Fail(upid, "snapshot failed")
			}

			select {
			case <-stop:
				return
			default:
			}
		}
	}()

	for range rounds {
		for i := range guests {
			if _, err := c.Snapshot().Create(ctx, 1000+i, &qemu.CreateSnapshotOptions{Snapname: "first"}); err != nil {
				close(stop)
				<-done
				t.Fatalf("snapshot of guest %d: %v", 1000+i, err)
			}
		}
	}

	close(stop)
	<-done

	for _, upid := range cl.Tasks().Running() {
		cl.Tasks().Fail(upid, "snapshot failed")
	}

	for i := range guests {
		cfg, err := c.Config(ctx, 1000+i, nil)
		if err != nil {
			t.Fatalf("config %d: %v", i, err)
		}

		if cfg.Lock != "" {
			t.Errorf("guest %d keeps the lock %q after its snapshot task failed", 1000+i, cfg.Lock)
		}
	}
}

// TestQemuSnapshotLocksTheConfig changes a guest's config while its
// snapshot task runs. Proxmox refuses the change, since the guest is locked,
// and the snapshot keeps the config the guest had when the task started.
func TestQemuSnapshotLocksTheConfig(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithManualTasks())
	cl.Node("pve1").AddVM(200, &qemu.Config{Name: "db"})

	c := cl.Client(t).Nodes("pve1").Qemu()
	ctx := context.Background()

	tk, err := c.Snapshot().Create(ctx, 200, &qemu.CreateSnapshotOptions{Snapname: "first"})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	list, err := c.Snapshot().List(ctx, 200)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	if !slices.ContainsFunc(list, func(s qemu.Snapshot) bool { return s.Name == "first" && s.SnapState == "prepare" }) {
		t.Errorf("a running snapshot task should list its snapshot in the prepare state, got %+v", list)
	}

	if err := c.UpdateConfig(ctx, 200, &qemu.Config{Name: "web"}); err == nil || !strings.Contains(err.Error(), "VM is locked (snapshot)") {
		t.Fatalf("a config update on a guest under a snapshot lock should be refused, got %v", err)
	}

	resize, err := c.Resize(ctx, 200, &qemu.ResizeOptions{Disk: "scsi0", Size: "2G"})
	if err != nil {
		t.Fatalf("resize: %v", err)
	}

	cl.Tasks().Complete(resize.UPID())

	if err := resize.Wait(ctx, nil); err == nil || !strings.Contains(err.Error(), "VM is locked (snapshot)") {
		t.Fatalf("a resize under a snapshot lock should fail its task, got %v", err)
	}

	cl.Tasks().Complete(tk.UPID())

	if err := tk.Wait(ctx, nil); err != nil {
		t.Fatalf("snapshot task: %v", err)
	}

	snap, err := c.Snapshot().GetConfig(ctx, 200, "first")
	if err != nil {
		t.Fatalf("snapshot config: %v", err)
	}

	if snap.Name != "db" {
		t.Errorf("the snapshot should hold the config of the request, got name %q", snap.Name)
	}
}

// TestQemuSnapshotCompleteFailRace ends each snapshot task with a Complete
// and a Fail at once. Whichever Proxmox-side outcome the task records, the
// guest has to agree: a failed task leaves no snapshot and no lock, and an
// OK one leaves a finished snapshot.
func TestQemuSnapshotCompleteFailRace(t *testing.T) {
	const guests = 300

	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithManualTasks())
	for i := range guests {
		cl.Node("pve1").AddVM(1000+i, &qemu.Config{Name: "db"})
	}

	c := cl.Client(t).Nodes("pve1").Qemu()
	ctx := context.Background()

	tasks := make([]*task.Task, guests)

	for i := range guests {
		tk, err := c.Snapshot().Create(ctx, 1000+i, &qemu.CreateSnapshotOptions{Snapname: "first"})
		if err != nil {
			t.Fatalf("snapshot of guest %d: %v", 1000+i, err)
		}

		tasks[i] = tk
	}

	start := make(chan struct{})

	var wg sync.WaitGroup

	for _, tk := range tasks {
		upid := tk.UPID()

		wg.Add(2)

		go func() {
			defer wg.Done()
			<-start
			cl.Tasks().Complete(upid)
		}()

		go func() {
			defer wg.Done()
			<-start
			cl.Tasks().Fail(upid, "snapshot failed")
		}()
	}

	close(start)
	wg.Wait()

	for i, tk := range tasks {
		vmid := 1000 + i

		status, err := tk.Status(ctx)
		if err != nil {
			t.Fatalf("status of guest %d's task: %v", vmid, err)
		}

		list, err := c.Snapshot().List(ctx, vmid)
		if err != nil {
			t.Fatalf("snapshots of guest %d: %v", vmid, err)
		}

		cfg, err := c.Config(ctx, vmid, nil)
		if err != nil {
			t.Fatalf("config of guest %d: %v", vmid, err)
		}

		taken := slices.ContainsFunc(list, func(s qemu.Snapshot) bool { return s.Name == "first" && s.SnapState == "" })
		if ok := status.ExitStatus == "OK"; ok != taken {
			t.Errorf("guest %d: task exit %q but snapshot taken is %v", vmid, status.ExitStatus, taken)
		}

		if cfg.Lock != "" {
			t.Errorf("guest %d keeps the lock %q", vmid, cfg.Lock)
		}
	}
}

func TestAddSnapshotRefused(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	vm := cl.Node("pve1").AddVM(200, &qemu.Config{Name: "db"}).AddSnapshot("first", &qemu.Config{})

	for _, name := range []string{"1abc", "a b", "has/slash", "current", "Pending", "first"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("AddSnapshot(%q) should panic", name)
				}
			}()

			vm.AddSnapshot(name, &qemu.Config{})
		}()
	}
}

func TestNodeVM(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	seedTemplate(cl)

	c := cl.Client(t)
	ctx := context.Background()
	full := true

	tk, err := c.Nodes("pve1").Qemu().Clone(ctx, 100, &qemu.CloneOptions{NewID: 101, Full: &full})
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("clone: %v", err)
	}

	if cl.Node("pve1").VM(102) != nil {
		t.Fatal("a guest that does not exist should be nil")
	}

	// A guest the caller created can be seeded like a seeded one.
	cl.Node("pve1").VM(101).AddSnapshot("first", &qemu.Config{Name: "copy"})

	if _, err := c.Nodes("pve1").Qemu().Snapshot().GetConfig(ctx, 101, "first"); err != nil {
		t.Fatalf("the seeded snapshot should be there: %v", err)
	}
}

func TestClusterNextID(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddVM(100, &qemu.Config{})

	c := cl.Client(t)
	ctx := context.Background()

	if id, err := c.Cluster().NextID(ctx, 0); err != nil || id != 101 {
		t.Fatalf("next free id: got %d, %v", id, err)
	}
	if id, err := c.Cluster().NextID(ctx, 500); err != nil || id != 500 {
		t.Fatalf("free hint: got %d, %v", id, err)
	}

	_, err := c.Cluster().NextID(ctx, 100)

	var apiErr *proxmox.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("used hint should be a 400, got %v", err)
	}
}

func TestFirewallRules(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddVM(100, &qemu.Config{})

	c := cl.Client(t)
	ctx := context.Background()
	fw := c.Nodes("pve1").Qemu().Firewall()
	rules := fw.Rules(100)

	actions := func() []string {
		t.Helper()

		list, err := rules.List(ctx)
		if err != nil {
			t.Fatalf("list: %v", err)
		}

		out := make([]string, len(list))
		for i, r := range list {
			if r.Pos != i {
				t.Fatalf("rule %d reports pos %d", i, r.Pos)
			}
			out[i] = r.Action
		}

		return out
	}

	for _, a := range []string{"a", "b", "c"} {
		if err := rules.Create(ctx, &firewall.RuleOptions{Type: firewall.RuleTypeGroup, Action: a}); err != nil {
			t.Fatalf("create %s: %v", a, err)
		}
	}

	if got := actions(); !slices.Equal(got, []string{"c", "b", "a"}) {
		t.Fatalf("create should insert at the top: %v", got)
	}

	rule, err := rules.Get(ctx, 0)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if rule.Enable != 0 {
		t.Fatalf("a rule created without enable should be disabled: %+v", rule)
	}

	moveto := 3
	if err := rules.Update(ctx, 0, &firewall.RuleOptions{MoveTo: &moveto}); err != nil {
		t.Fatalf("move: %v", err)
	}
	if got := actions(); !slices.Equal(got, []string{"b", "a", "c"}) {
		t.Fatalf("moveto past the end should append: %v", got)
	}

	if err := rules.Delete(ctx, 0, ""); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := actions(); !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("delete should renumber: %v", got)
	}

	if err := rules.Delete(ctx, 2, ""); !proxmox.IsUnexpected(err) {
		t.Fatalf("deleting past the end should fail, got %v", err)
	}

	if err := fw.Options(100).Update(ctx, &firewall.Options{Enable: 1, PolicyIn: firewall.PolicyDrop}); err != nil {
		t.Fatalf("options update: %v", err)
	}

	opts, err := fw.Options(100).Get(ctx)
	if err != nil {
		t.Fatalf("options get: %v", err)
	}
	if opts.Enable != 1 || opts.PolicyIn != firewall.PolicyDrop {
		t.Fatalf("options not stored: %+v", opts)
	}
}

func TestPools(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithPool("a"), fakeapi.WithPool("b"))
	cl.Node("pve1").AddVM(100, &qemu.Config{Name: "web"})

	c := cl.Client(t)
	ctx := context.Background()
	remove := true
	allowMove := true

	members := func(id string) []int {
		t.Helper()

		p, err := c.Pools().Get(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}

		out := make([]int, 0, len(p.Members))
		for _, m := range p.Members {
			out = append(out, m.VMID)
		}

		return out
	}

	if err := c.Pools().Update(ctx, "a", &pools.UpdateOptions{VMIDs: []int{100}}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if got := members("a"); !slices.Equal(got, []int{100}) {
		t.Fatalf("pool a: %v", got)
	}

	if err := c.Pools().Update(ctx, "b", &pools.UpdateOptions{VMIDs: []int{100}}); !proxmox.IsUnexpected(err) {
		t.Fatalf("adding a member of another pool should fail, got %v", err)
	}
	if err := c.Pools().Update(ctx, "b", &pools.UpdateOptions{VMIDs: []int{100}, AllowMove: &allowMove}); err != nil {
		t.Fatalf("move: %v", err)
	}
	if a, b := members("a"), members("b"); len(a) != 0 || !slices.Equal(b, []int{100}) {
		t.Fatalf("allow-move should move the guest: a=%v b=%v", a, b)
	}

	if err := c.Pools().Update(ctx, "b", &pools.UpdateOptions{VMIDs: []int{100}, Remove: &remove}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if got := members("b"); len(got) != 0 {
		t.Fatalf("pool b after remove: %v", got)
	}

	if _, err := c.Pools().Get(ctx, "missing"); !proxmox.IsNotFound(err) {
		t.Fatalf("unknown pool should be not found, got %v", err)
	}
}

func TestStorageUpload(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddStorage("local", "dir")

	c := cl.Client(t)
	ctx := context.Background()

	upload := func() (*task.Task, error) {
		return c.Nodes("pve1").Storage().Upload(ctx, "local", &storage.UploadOptions{
			Content: "iso", Filename: "seed.iso", File: strings.NewReader("data"),
		})
	}

	tk, err := upload()
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("upload: %v", err)
	}

	vols, err := c.Nodes("pve1").Storage().Content("local").List(ctx, nil)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(vols) != 1 || vols[0].VolID != "local:iso/seed.iso" || vols[0].Size != 4 {
		t.Fatalf("uploaded volume: %+v", vols)
	}

	if _, err := upload(); err == nil {
		t.Fatalf("uploading over an existing file should fail")
	}
}

func TestFailRequests(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	seedTemplate(cl)

	c := cl.Client(t)
	ctx := context.Background()
	full := true
	vm := c.Nodes("pve1").Qemu()
	clone := func(newID int) (*task.Task, error) {
		return vm.Clone(ctx, 100, &qemu.CloneOptions{NewID: newID, Full: &full})
	}

	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/clone", fakeapi.WithFaultMessage("boom"))

	if _, err := clone(101); !proxmox.IsUnexpected(err) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("faulted clone should fail with the fault message, got %v", err)
	}
	if _, err := vm.Config(ctx, 101, nil); !proxmox.IsNotFound(err) {
		t.Fatalf("a faulted request should change nothing, got %v", err)
	}

	if _, err := vm.Config(ctx, 100, nil); err != nil {
		t.Fatalf("other routes should be unaffected: %v", err)
	}

	cl.FailRequests("POST /nodes/{node}/qemu/{vmid}/clone", fakeapi.AsFailedTask())

	tk, err := clone(101)
	if err := waitTask(t, tk, err); err == nil {
		t.Fatalf("clone task should fail")
	}
	if _, err := vm.Config(ctx, 101, nil); err != nil {
		t.Fatalf("a failed task keeps its work: %v", err)
	}

	cl.FailRequests("PUT /nodes/{node}/qemu/{vmid}/config")

	if err := vm.UpdateConfig(ctx, 100, &qemu.Config{Name: "x"}); !proxmox.IsUnexpected(err) {
		t.Fatalf("a fault on a bare-registered route should match its method, got %v", err)
	}
	if _, err := vm.Config(ctx, 100, nil); err != nil {
		t.Fatalf("GET on the same path should be unaffected: %v", err)
	}

	cl.ClearFaults()

	tk, err = clone(102)
	if err := waitTask(t, tk, err); err != nil {
		t.Fatalf("clone after ClearFaults: %v", err)
	}
}

func TestStorageListContentFilter(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"))
	cl.Node("pve1").AddStorage("local", "dir", fakeapi.WithContentTypes("iso", "vztmpl"))
	cl.Node("pve1").AddStorage("local-lvm", "lvmthin", fakeapi.WithContentTypes("images"))
	cl.Node("pve1").AddStorage("any", "dir")

	c := cl.Client(t)

	list, err := c.Nodes("pve1").Storage().List(context.Background(), &storage.ListOptions{Content: []string{"iso"}})
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	ids := make([]string, 0, len(list))
	for _, s := range list {
		ids = append(ids, s.Storage)
	}

	if !slices.Equal(ids, []string{"any", "local"}) {
		t.Fatalf("iso-capable storages: %v", ids)
	}
}

func TestTasksRunning(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve1"), fakeapi.WithManualTasks())
	cl.Node("pve1").AddVM(100, &qemu.Config{})

	c := cl.Client(t)

	tk, err := c.Nodes("pve1").Qemu().Start(context.Background(), 100, nil)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	running := cl.Tasks().Running()
	if !slices.Equal(running, []string{tk.UPID()}) || strings.Split(running[0], ":")[5] != "qmstart" {
		t.Fatalf("running tasks: %v", running)
	}

	cl.Tasks().Complete(tk.UPID())

	if running := cl.Tasks().Running(); len(running) != 0 {
		t.Fatalf("a completed task is not running: %v", running)
	}
}
