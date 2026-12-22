package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/peer"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// HostMachine is a machine that the controller reaches through its host
// service (go/docs/HOST-API.md).
type HostMachine struct {
	name   string
	client *hostservice.Client
	// instance is the machine's installation identity from the
	// configuration; empty when the deployment gives none.
	instance string
	// head is the head mark of the configuration (MachineStatus.Head).
	head     bool
	roster   peer.Roster
	topology *delivery
	// update is the update pin of the configuration; nil compares
	// nothing. The client sends it with PUT /v1/update, which the role
	// controller reaches.
	update *hostservice.UpdatePin
}

// NewHostMachine names the machine and its host service. The name is the
// one by which the other machines of the fleet know it as a worker host.
// The controller calls the host service with identity, its own key and
// certificate.
func NewHostMachine(name string, identity tls.Certificate, endpoint hostservice.Endpoint) (*HostMachine, error) {
	if !attempt.ValidName(name) {
		return nil, fmt.Errorf("invalid machine name %q", name)
	}
	client, err := hostservice.NewClient(identity, endpoint)
	if err != nil {
		return nil, fmt.Errorf("machine %s: %w", name, err)
	}
	return &HostMachine{name: name, client: client}, nil
}

func (m *HostMachine) Name() string { return m.name }

// InstanceID is the machine's installation identity, which binds the
// controller's outbox releases to this installation.
func (m *HostMachine) InstanceID() string { return m.instance }

func (m *HostMachine) Status(ctx context.Context) (MachineStatus, error) {
	status, err := m.client.Status(ctx)
	if err != nil {
		return MachineStatus{}, err
	}
	v := MachineStatus{Roster: m.roster, Toolchains: status.Info.Toolchains, SourceFormat: status.Info.SourceFormat,
		Attempts: len(status.Attempts), MaxRunningAttempts: status.MaxRunningAttempts, MaxWorkers: status.MaxWorkers, MaxSlots: status.MaxSlots,
		FreeBytes: status.FreeBytes, MinFreeBytes: status.MinFreeBytes, HeadWorkerSlots: status.HeadWorkerSlots,
		Preparations: len(status.Preparations), MaxPreparations: status.MaxPreparations, CuencaRevision: status.Info.CuencaRevision, Head: m.head}
	for _, w := range status.Workers {
		v.Workers = append(v.Workers, WorkerUse{Attempt: w.Attempt, Slots: w.Spec.Slots})
	}
	v.UnallocatedBytes = status.UnallocatedBytes
	for _, t := range status.Templates {
		v.Templates = append(v.Templates, machineTemplate(t))
	}
	if status.Info.Version != hostservice.InfoVersion {
		v.Unfit = fmt.Sprintf("the machine speaks the host API version %d; this controller speaks version %d", status.Info.Version, hostservice.InfoVersion)
	}
	if m.topology != nil {
		current := status.Info.Topology
		desired := m.topology.desired
		v.InstalledTopology = current
		m.topology.reconcile(m.client, m.name, current)
		v.Roster.Through = -1
		if current == nil || !current.Complete || current.Revision < m.roster.Through || current.Revision > desired.Revision ||
			(current.Revision == desired.Revision && !desired.Matches(current)) {
			v.Unfit = "the worker has no confirmed topology"
		} else {
			v.Roster.Through = current.Revision
		}
	} else if m.roster.Through > 0 && (status.Info.Invitation == nil || status.Info.Invitation.PeerRevision < m.roster.Through) {
		v.Unfit = "the worker has not confirmed its activated peer revision"
	}
	if v.HeadWorkerSlots != nil && *v.HeadWorkerSlots < 0 {
		v.Unfit = "the machine advertised negative head compiler capacity"
	}
	if m.update != nil && status.Info.UpdatePin != m.update.ID {
		// The machine installs the pin when it is idle, and starts again. It
		// gets the pin also when it is unfit for another reason.
		reason := fmt.Sprintf("the machine runs the update pin %q; the configuration pins %q", status.Info.UpdatePin, m.update.ID)
		if _, err := m.client.PutUpdate(ctx, *m.update); err != nil {
			reason += "; the pin did not reach the machine: " + err.Error()
		}
		if v.Unfit == "" {
			v.Unfit = reason
		} else {
			v.Unfit += "; " + reason
		}
	}
	return v, nil
}

// refused wraps ErrStartRefused around an answer of 400, 404 or 409: the
// machine will not run the attempt. Any other error says nothing about the
// attempt.
func refused(err error) error {
	if status, ok := errors.AsType[*hostservice.StatusError](err); ok {
		switch status.Code {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
			return fmt.Errorf("%w: %w", ErrStartRefused, err)
		}
	}
	return err
}

func (m *HostMachine) HasSource(ctx context.Context, digest string) (bool, error) {
	return m.client.HasSource(ctx, digest)
}

func (m *HostMachine) UploadSource(ctx context.Context, digest, path string) error {
	return m.client.Upload(ctx, digest, path)
}

func (m *HostMachine) Prepare(ctx context.Context, spec preparation.Spec) (preparation.Status, error) {
	status, err := m.client.StartPreparation(ctx, spec)
	var answer *hostservice.StatusError
	if errors.As(err, &answer) && answer.Code == http.StatusTooManyRequests {
		return status, fmt.Errorf("%w: %w", ErrBusy, err)
	}
	return status, refused(err)
}

func (m *HostMachine) Preparation(ctx context.Context, name string) (preparation.Status, error) {
	return m.client.Preparation(ctx, name)
}

func (m *HostMachine) CancelPreparation(ctx context.Context, name string) error {
	_, err := m.client.CancelPreparation(ctx, name)
	return err
}

func (m *HostMachine) PreparationLog(ctx context.Context, name string, w io.Writer) error {
	return m.client.PreparationLog(ctx, name, w)
}

func (m *HostMachine) ReleasePreparation(ctx context.Context, name string) error {
	err := m.client.ReleasePreparation(ctx, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *HostMachine) Start(ctx context.Context, spec AttemptSpec) error {
	_, err := m.client.StartAttempt(ctx, attempt.Spec{Version: attempt.Version, Name: spec.Name, Frontend: spec.Frontend,
		SourceFormat: spec.SourceFormat, SourceSHA256: spec.SourceSHA256,
		CacheKey: spec.CacheKey, ToolchainSHA256: spec.ToolchainSHA256, Project: spec.Project, WorkerCache: spec.WorkerCache, CriticalPath: spec.CriticalPath, LakeArguments: spec.LakeArguments, CleanProject: spec.CleanProject, Publish: spec.Publish, Session: spec.Session,
		RetryMapSHA256: spec.RetryMapSHA256, DeadlineSeconds: spec.DeadlineSeconds, Workers: spec.Workers, WorkerSlots: spec.WorkerSlots, WorkerSlotsByHost: spec.WorkerSlotsByHost,
		MaxLateWorkers: spec.MaxLateWorkers, MaxLateSlots: spec.MaxLateSlots})
	return refused(err)
}

func (m *HostMachine) Inspect(ctx context.Context, name string) (AttemptStatus, error) {
	status, err := m.client.Attempt(ctx, name)
	if err != nil {
		return AttemptStatus{}, err
	}
	return AttemptStatus{Ended: status.State == attempt.StateEnded, Result: status.Result}, nil
}

func (m *HostMachine) Cancel(ctx context.Context, name string) error {
	_, err := m.client.CancelAttempt(ctx, name)
	return err
}

func (m *HostMachine) Log(ctx context.Context, name string, w io.Writer) (diaglog.Segments, error) {
	return m.client.AttemptLogStored(ctx, name, "?view=bounded", w)
}

func (m *HostMachine) LogRange(ctx context.Context, name string, from int64) (io.ReadCloser, int64, int64, error) {
	return m.client.AttemptLogRange(ctx, name, from)
}

func (m *HostMachine) RuntimeLogs(ctx context.Context, name string, w io.Writer) error {
	return m.client.AttemptRuntimeLogs(ctx, name, w)
}

func (m *HostMachine) Release(ctx context.Context, name string) error {
	_, err := m.client.ReleaseAttempt(ctx, name, false)
	return err
}

// DeleteSession removes what a build session keeps on the host.
func (m *HostMachine) DeleteSession(ctx context.Context, id string) error {
	return m.client.DeleteSession(ctx, id)
}

func (m *HostMachine) ReleaseSealed(ctx context.Context, name string) (TemplateSeal, error) {
	outcome, err := m.client.ReleaseAttempt(ctx, name, true)
	seal := TemplateSeal{Reason: outcome.Reason}
	if outcome.Template != nil {
		t := machineTemplate(*outcome.Template)
		seal.Template = &t
	}
	return seal, err
}

func machineTemplate(t hostservice.TemplateStatus) MachineTemplate {
	return MachineTemplate{ID: t.ID, Scope: t.Key.Scope, Project: t.Key.Project, SealedAt: t.SealedAt}
}

func (m *HostMachine) CacheFile(ctx context.Context, name, kind string, w io.Writer) error {
	return m.client.AttemptCacheFile(ctx, name, kind, w)
}

// Workspace inspects retained outputs without releasing the head.
func (m *HostMachine) Workspace(ctx context.Context, handle string) (workspace.Record, error) {
	return m.client.Inspect(ctx, handle)
}

// ReleaseOutbox runs one step of the host's cleanup of an abandoned
// attempt's outbox (outboxMachine).
func (m *HostMachine) ReleaseOutbox(ctx context.Context, name string, release OutboxRelease) (bool, error) {
	return m.client.ReleaseOutbox(ctx, name, hostservice.OutboxRelease{CacheKey: release.CacheKey, AuthoritySHA256: release.AuthoritySHA256,
		AckSHA256: release.AckSHA256, InstanceID: release.InstanceID})
}
