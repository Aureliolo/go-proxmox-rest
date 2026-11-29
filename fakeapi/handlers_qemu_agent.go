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
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
)

// agentCommandMethods lists the guest agent commands real Proxmox serves
// through its generic handler, which answers HTTP 200 with
// {"result": <agent reply>} without looking inside the reply, and the one
// method each is registered under. Exec, file and set-user-password check
// the agent's reply on the server and are not modeled.
var agentCommandMethods = map[string]string{
	"fsfreeze-freeze":        http.MethodPost,
	"fsfreeze-status":        http.MethodPost,
	"fsfreeze-thaw":          http.MethodPost,
	"fstrim":                 http.MethodPost,
	"get-fsinfo":             http.MethodGet,
	"get-host-name":          http.MethodGet,
	"get-memory-block-info":  http.MethodGet,
	"get-memory-blocks":      http.MethodGet,
	"get-osinfo":             http.MethodGet,
	"get-time":               http.MethodGet,
	"get-timezone":           http.MethodGet,
	"get-users":              http.MethodGet,
	"get-vcpus":              http.MethodGet,
	"info":                   http.MethodGet,
	"network-get-interfaces": http.MethodGet,
	"ping":                   http.MethodPost,
	"shutdown":               http.MethodPost,
	"suspend-disk":           http.MethodPost,
	"suspend-hybrid":         http.MethodPost,
	"suspend-ram":            http.MethodPost,
}

// agentFrozenCommands are the commands qemu-ga still runs while the
// guest's filesystems are frozen (ga_freeze_allowlist in qga/main.c). It
// disables every other one.
var agentFrozenCommands = map[string]bool{
	"fsfreeze-status": true, "fsfreeze-thaw": true, "info": true, "ping": true,
}

// agentResult is the {"result": ...} body a generic agent command answers
// with.
type agentResult struct {
	Result json.RawMessage `json:"result"`
}

// handleQemuAgent backs /nodes/{node}/qemu/{vmid}/agent/{command} for the
// commands in agentCommandMethods. Like real Proxmox, a guest that isn't
// running or has no agent configured gets a 500; otherwise the command
// answers with whatever VM.SetAgentResult or VM.FailAgentCommand seeded,
// a guest error included, with HTTP 200.
//
// A guest with VM.ModelAgentFreeze keeps the freeze state like qemu-ga does,
// and the fsfreeze commands answer it unless a result is seeded: freeze the
// number of frozen filesystems, thaw the number thawed, status "frozen" or
// "thawed". While frozen, the agent refuses every command but status, thaw,
// info and ping with a CommandNotFound guest error. Starting, stopping or
// resetting the guest thaws it, since the agent starts afresh. Any other
// guest answers only what is seeded.
func handleQemuAgent(w http.ResponseWriter, r *http.Request, n *nodeState) {
	command := r.PathValue("command")

	method, ok := agentCommandMethods[command]
	if !ok {
		notFound(w, "agent command")
		return
	}

	if r.Method != method {
		methodNotAllowed(w)
		return
	}

	vmid, ok := pathVMID(w, r)
	if !ok {
		return
	}

	n.cs.mu.Lock()
	defer n.cs.mu.Unlock()

	vm := n.guests[vmid]
	if vm == nil {
		notFound(w, "vm")
		return
	}

	if vm.status != qemu.VMStatusRunning {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("VM %d is not running", vmid), nil)
		return
	}

	if !agentEnabled(vm.cfg["agent"]) {
		writeError(w, http.StatusInternalServerError, "No QEMU guest agent configured", nil)
		return
	}

	if vm.freezeModel && vm.frozen && !agentFrozenCommands[command] {
		writeData(w, map[string]map[string]agentError{"result": {"error": {
			Class: "CommandNotFound",
			Desc:  fmt.Sprintf("Command guest-%s has been disabled: the agent is in frozen state", command),
		}}})

		return
	}

	result, ok := vm.agentResults[command]
	if vm.freezeModel && (!ok || !isAgentError(result)) {
		if answer := applyFreeze(vm, command); !ok && answer != nil {
			result, _ = json.Marshal(answer) //nolint:errchkjson // an int or a string always encodes
			ok = true
		}
	}

	if !ok {
		writeError(w, http.StatusInternalServerError,
			fmt.Sprintf("fakeapi: no agent result seeded for %q on VM %d", command, vmid), nil)
		return
	}

	writeData(w, agentResult{Result: result})
}

// applyFreeze applies an fsfreeze command to vm's freeze state and returns
// what qemu-ga answers, or nil for any other command. Called with state.mu
// held.
func applyFreeze(vm *vmState, command string) any {
	switch command {
	case "fsfreeze-freeze":
		vm.frozen = true
		return 1
	case "fsfreeze-thaw":
		thawed := 0
		if vm.frozen {
			thawed = 1
		}

		vm.frozen = false

		return thawed
	case "fsfreeze-status":
		if vm.frozen {
			return "frozen"
		}

		return "thawed"
	}

	return nil
}

// agentError is the error object qemu-ga answers a failed command with.
type agentError struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

// isAgentError reports whether a seeded agent result is a guest error, as
// VM.FailAgentCommand seeds one.
func isAgentError(result json.RawMessage) bool {
	var e struct {
		Error *agentError `json:"error"`
	}

	return json.Unmarshal(result, &e) == nil && e.Error != nil
}

// agentEnabled reports whether a guest's "agent" config property enables
// the guest agent, in either of the forms Proxmox accepts ("1" or
// "enabled=1,...").
func agentEnabled(value string) bool {
	if value == "" {
		return false
	}

	var a qemu.Agent
	if err := a.UnmarshalJSON([]byte(strconv.Quote(value))); err != nil {
		return false
	}

	return a.Enabled != nil && *a.Enabled
}
