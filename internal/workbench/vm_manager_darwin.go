package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
)

// The pipe to the bundled helper carries only these values. In particular
// errors never serialize raw job logs, controller records or account views.
type vmRequest struct {
	Action    string `json:"action"`
	ID        string `json:"id,omitempty"`
	Revision  string `json:"revision,omitempty"`
	Name      string `json:"name,omitempty"`
	Directory string `json:"directory,omitempty"`
}

type vmRow struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Default   bool   `json:"isDefault"`
	Current   bool   `json:"current"`
	Revision  string `json:"revision"`
	State     string `json:"state"`
	Running   bool   `json:"running"`
	CPUs      int    `json:"cpus"`
	Memory    int    `json:"memory"`
	Automatic bool   `json:"automatic"`
	Issue     string `json:"issue"`
}

type vmReply struct {
	Rows   []vmRow `json:"rows,omitempty"`
	Config string  `json:"config,omitempty"`
	Issue  string  `json:"issue,omitempty"`
}

func DesktopVM(current string, input io.Reader, output io.Writer) error {
	var req vmRequest
	dec := json.NewDecoder(io.LimitReader(input, 16384))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		return errVMProfile
	}
	r, err := newVMRegistry(current)
	if err != nil {
		return err
	}
	if err := os.Mkdir(r.root, 0700); err != nil && !os.IsExist(err) {
		return errVMProfile
	}
	if _, err := r.identity(r.root); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	reply, err := r.execute(ctx, req)
	if err != nil {
		switch err {
		case errVMProfile, errVMName, errVMBusy, errVMState, errVMJob:
			reply = vmReply{Issue: err.Error()}
		default:
			reply = vmReply{Issue: "state"}
		}
	}
	return json.NewEncoder(output).Encode(reply)
}

func (r vmRegistry) execute(ctx context.Context, req vmRequest) (vmReply, error) {
	if req.Action == "create" || req.Action == "add" {
		if (req.Action == "create") != (req.Directory == "") || req.ID != "" {
			return vmReply{}, errVMProfile
		}
		_, err := r.add(req.Name, req.Directory)
		return vmReply{}, err
	}
	if req.Directory != "" || req.Name != "" {
		return vmReply{}, errVMProfile
	}
	profiles, err := r.profiles()
	if err != nil {
		return vmReply{}, err
	}
	if req.Action == "list" {
		ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
		defer cancel()
		rows := make([]vmRow, len(profiles))
		var wg sync.WaitGroup
		limit := make(chan struct{}, 4)
		for i, p := range profiles {
			limit <- struct{}{}
			wg.Go(func() {
				defer func() { <-limit }()
				rows[i] = r.inspect(ctx, p)
			})
		}
		wg.Wait()
		return vmReply{Rows: rows}, nil
	}
	index := slices.IndexFunc(profiles, func(p vmProfile) bool { return p.ID == req.ID })
	if index < 0 || !slices.Contains([]string{"open", "start", "stop", "restart"}, req.Action) {
		return vmReply{}, errVMProfile
	}
	p := profiles[index]
	if r.check(p) != nil {
		return vmReply{}, errVMProfile
	}
	if req.Action == "open" {
		free, err := controllerLockStatus(p.Directory)
		if err != nil {
			return vmReply{}, errVMState
		}
		if !free {
			c, err := connectHostCage(ctx, p.config(), false)
			if err != nil {
				return vmReply{}, errVMState
			}
			c.close()
		}
		return vmReply{Config: p.config()}, nil
	}

	lock, err := vmLock(filepath.Join(p.Directory, "vm-operation.lock"))
	if err != nil {
		return vmReply{}, err
	}
	defer lock.Close()
	row := r.inspect(ctx, p)
	start := req.Action == "start"
	if req.Revision != row.Revision || start && row.State != "stopped" || !start && (row.State != "running" || req.Revision == "") {
		return vmReply{}, errVMState
	}
	c, err := connectHostCage(ctx, p.config(), start)
	if err != nil {
		return vmReply{}, errVMState
	}
	defer c.close()
	if start && row.Revision == "" {
		// A cold start may resume a previously trusted local login. A
		// manual lock or first launch always returns to the native window.
		cliResumeTrusted(ctx, c)
	}
	return vmReply{}, runVMAction(ctx, c, req)
}

func (r vmRegistry) inspect(ctx context.Context, p vmProfile) vmRow {
	row := vmRow{ID: p.ID, Name: p.Name, Default: p.Directory == r.root, Current: sameControllerConfig(r.current, p.config()), State: "error", Issue: "profile"}
	if r.check(p) != nil {
		return row
	}
	row.Issue = "state"
	if ctx.Err() != nil {
		return row
	}
	limits, err := cage.LoadResourceAllocation(p.config())
	if err == nil {
		row.Memory, row.CPUs, err = limits.Limits(cage.SampleHostMemory())
		row.Automatic = limits.Automatic
	}
	if err != nil {
		row.Issue = "resources"
		return row
	}
	free, err := controllerLockStatus(p.Directory)
	if err != nil {
		return row
	}
	if free {
		running, err := controllerVMState(p.Directory)
		// An orphaned workload is not a stopped VM.
		if err != nil || running {
			return row
		}
		s := Server{configPath: p.config(), profile: p.Directory}
		init, err := s.initializationState()
		if err != nil {
			return row
		}
		row.State, row.Issue = "stopped", ""
		if _, err := os.Stat(filepath.Join(p.Directory, "account.json")); os.IsNotExist(err) || init.Required || !init.Prepared {
			row.State = "setup"
		}
		return row
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	c, err := connectHostCage(ctx, p.config(), false)
	if err != nil {
		return row
	}
	defer c.close()
	view, err := c.localControl(ctx, "status", desktopLocalRequest{})
	if err != nil || !view.Known {
		return row
	}
	row.Revision, row.Running = view.ControllerID, view.Running
	if view.Busy {
		row.State, row.Issue = "busy", ""
		return row
	}
	var account struct{ Exists, Unlocked bool }
	if cliCall(ctx, c, "GET", "/api/account", nil, &account) != nil {
		return row
	}
	switch {
	case !account.Exists:
		row.State = "setup"
	case !account.Unlocked:
		row.State = "locked"
	case view.Running:
		row.State = "running"
	default:
		var init initializationView
		if cliCall(ctx, c, "GET", "/api/environment/initialization", nil, &init) != nil {
			return row
		}
		row.State = "stopped"
		if init.Required || !init.Prepared {
			row.State = "setup"
		}
	}
	row.Issue = ""
	if view.JobFailed && account.Unlocked {
		row.Issue = "job"
	}
	return row
}

func runVMAction(ctx context.Context, c *controllerClient, req vmRequest) error {
	view, err := c.localControl(ctx, "status", desktopLocalRequest{})
	if err != nil || !view.Known || view.Busy || req.Revision != "" && view.ControllerID != req.Revision {
		return errVMState
	}
	switch req.Action {
	case "stop", "restart":
		if !view.Running || req.Revision == "" {
			return errVMState
		}
		// Use the first phase of the launcher's two-phase release. Admission
		// rechecks the confirmed owner, VM, job, terminals and unlock under
		// the controller lock. Keep the controller and window connected.
		stop, err := c.localControl(ctx, "release", desktopLocalRequest{ControllerID: req.Revision, Running: true, Terminals: view.LiveTerminals, Stop: true})
		if errors.Is(err, errDesktopLocalLocked) {
			return errVMState
		}
		if err != nil || !stop.JobRunning || stop.JobID == "" {
			return errVMState
		}
		if waitCLIJob(ctx, c, Job{ID: stop.JobID, Running: true}, false) != nil {
			return errVMJob
		}
		view, err = c.localControl(ctx, "status", desktopLocalRequest{})
		if err != nil || !view.Known || view.JobID != stop.JobID || view.JobFailed || view.Busy || view.Running || view.LiveTerminals != 0 {
			return errVMState
		}
		if req.Action == "stop" {
			return nil
		}
	case "start":
		if view.Running {
			return errVMState
		}
	default:
		return errVMState
	}
	var init initializationView
	if cliCall(ctx, c, "GET", "/api/environment/initialization", nil, &init) != nil || init.Required || !init.Prepared {
		return errVMState
	}
	if runCLILifecycle(ctx, c, "start", false) != nil {
		return errVMJob
	}
	view, err = c.localControl(ctx, "status", desktopLocalRequest{})
	if err != nil || !view.Known || !view.Running {
		return errVMJob
	}
	return nil
}
