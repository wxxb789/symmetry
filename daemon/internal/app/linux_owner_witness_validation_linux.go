//go:build linux && amd64

package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness/claude"
	"github.com/wxxb789/symmetry/daemon/internal/harness/codex"
	"github.com/wxxb789/symmetry/daemon/internal/harness/opencode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/pi"
	"github.com/wxxb789/symmetry/daemon/internal/linuxpreflight"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

type linuxV2NativeWitnessRequestWire struct {
	Version        int                         `json:"version"`
	Case           string                      `json:"case"`
	Harness        string                      `json:"harness"`
	RunKey         linuxV2NativeWitnessRunKey  `json:"run_key"`
	ReplayRequired bool                        `json:"replay_required,omitempty"`
	Fence          protocol.Fence              `json:"fence"`
	Claim          json.RawMessage             `json:"claim"`
	Subject        protocol.Subject            `json:"subject"`
	Barrier        linuxV2NativeWitnessBarrier `json:"barrier"`
	DropAckAfter   string                      `json:"drop_ack_after,omitempty"`
}

type linuxV2NativeWitnessWorkWire struct {
	Goal                 string          `json:"goal"`
	AgentProfile         string          `json:"agent_profile"`
	Workspace            string          `json:"workspace"`
	Input                json.RawMessage `json:"input,omitempty"`
	RequiredCapabilities map[string]bool `json:"required_capabilities,omitempty"`
}

type linuxV2NativeWitnessProviderGrantWire struct {
	ResourceID string   `json:"resource_id"`
	Provider   string   `json:"provider"`
	Kind       string   `json:"kind"`
	Operations []string `json:"operations"`
}

type linuxV2NativeWitnessProviderAccessWire struct {
	Path   string                                  `json:"path"`
	Token  string                                  `json:"token"`
	Grants []linuxV2NativeWitnessProviderGrantWire `json:"grants"`
}

type linuxV2NativeWitnessClaimWire struct {
	RunID            string                       `json:"run_id"`
	TaskID           string                       `json:"task_id"`
	Generation       int64                        `json:"generation"`
	HarnessSessionID *string                      `json:"harness_session_id"`
	HarnessBindingID *string                      `json:"harness_binding_id"`
	ClaimID          string                       `json:"claim_id"`
	LeaseToken       string                       `json:"lease_token"`
	LeaseExpiresAt   time.Time                    `json:"lease_expires_at"`
	LeaseRemainingMS int64                        `json:"lease_remaining_ms"`
	Work             linuxV2NativeWitnessWorkWire `json:"work"`
	ProviderAccess   json.RawMessage              `json:"provider_access,omitempty"`
}

func decodeLinuxV2NativeWitnessConfig(contents []byte) (config.Config, error) {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var value config.Config
	if err := decoder.Decode(&value); err != nil {
		return config.Config{}, fmt.Errorf("decode strict owner witness config: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return config.Config{}, err
	}
	if err := value.Validate(); err != nil {
		return config.Config{}, fmt.Errorf("validate strict owner witness config: %w", err)
	}
	return value, nil
}

func decodeLinuxV2NativeWitnessRequest(contents []byte) (linuxV2NativeWitnessRequest, error) {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var wire linuxV2NativeWitnessRequestWire
	if err := decoder.Decode(&wire); err != nil {
		return linuxV2NativeWitnessRequest{}, fmt.Errorf("decode strict owner witness request: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return linuxV2NativeWitnessRequest{}, err
	}
	claim, err := decodeLinuxV2NativeWitnessClaim(wire.Claim)
	if err != nil {
		return linuxV2NativeWitnessRequest{}, err
	}
	return linuxV2NativeWitnessRequest{
		Version: wire.Version, Case: wire.Case, Harness: wire.Harness,
		RunKey: wire.RunKey, ReplayRequired: wire.ReplayRequired, Fence: wire.Fence, Claim: claim,
		Subject: wire.Subject, Barrier: wire.Barrier, DropAckAfter: wire.DropAckAfter,
	}, nil
}

func decodeLinuxV2NativeWitnessClaim(contents json.RawMessage) (protocol.ClaimResponse, error) {
	if len(contents) == 0 || !json.Valid(contents) {
		return protocol.ClaimResponse{}, errors.New("owner witness claim is missing or malformed")
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var wire linuxV2NativeWitnessClaimWire
	if err := decoder.Decode(&wire); err != nil {
		return protocol.ClaimResponse{}, fmt.Errorf("decode authentic Control ClaimResponse fixture: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return protocol.ClaimResponse{}, err
	}
	var access *protocol.ProviderAccess
	if len(wire.ProviderAccess) > 0 {
		if bytes.Equal(bytes.TrimSpace(wire.ProviderAccess), []byte("null")) {
			return protocol.ClaimResponse{}, errors.New("Control ClaimResponse contains null provider_access")
		}
		accessDecoder := json.NewDecoder(bytes.NewReader(wire.ProviderAccess))
		accessDecoder.DisallowUnknownFields()
		var decoded linuxV2NativeWitnessProviderAccessWire
		if err := accessDecoder.Decode(&decoded); err != nil {
			return protocol.ClaimResponse{}, fmt.Errorf("decode claim-scoped provider access: %w", err)
		}
		if err := requireJSONEOF(accessDecoder); err != nil {
			return protocol.ClaimResponse{}, err
		}
		access = &protocol.ProviderAccess{Path: decoded.Path, Token: decoded.Token, Grants: make([]protocol.ProviderGrant, len(decoded.Grants))}
		for index, grant := range decoded.Grants {
			access.Grants[index] = protocol.ProviderGrant{
				ResourceID: grant.ResourceID, Provider: grant.Provider, Kind: grant.Kind,
				Operations: append([]string(nil), grant.Operations...),
			}
		}
	}
	work := protocol.Work{
		Goal: wire.Work.Goal, AgentProfile: wire.Work.AgentProfile,
		Workspace: wire.Work.Workspace, Input: append(json.RawMessage(nil), wire.Work.Input...),
	}
	if wire.Work.RequiredCapabilities != nil {
		work.RequiredCapabilities = make(map[string]bool, len(wire.Work.RequiredCapabilities))
		for name, enabled := range wire.Work.RequiredCapabilities {
			work.RequiredCapabilities[name] = enabled
		}
	}
	return protocol.ClaimResponse{
		RunID: wire.RunID, TaskID: wire.TaskID, Generation: wire.Generation,
		HarnessSessionID: wire.HarnessSessionID, HarnessBindingID: wire.HarnessBindingID,
		ClaimID: wire.ClaimID, LeaseToken: wire.LeaseToken, LeaseExpiresAt: wire.LeaseExpiresAt,
		LeaseRemainingMS: wire.LeaseRemainingMS, Work: work, ProviderAccess: access,
	}, nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("fixture contains trailing JSON")
		}
		return errors.New("fixture contains trailing data")
	}
	return nil
}

func validateLinuxV2NativeWitnessPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.IndexByte(path, 0) >= 0 {
		return errors.New("fixture path must be a canonical absolute path")
	}
	relative, err := filepath.Rel(linuxV2NativeOwnerWitnessRoot, path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("fixture path is outside /opt/symmetry-owner-test")
	}
	return nil
}

func validateLinuxV2NativeWitnessStateDirectoryPath(path string, owner linuxgate.OwnerConfig) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.IndexByte(path, 0) >= 0 {
		return errors.New("owner witness StateDir must be a canonical absolute path")
	}
	if path != owner.StateDir {
		return errors.New("owner witness StateDir must exactly match the root-installed OwnerConfig.StateDir")
	}
	if path == linuxV2NativeOwnerWitnessStateDir {
		return nil
	}
	return validateLinuxV2NativeWitnessPath(path)
}

func readLinuxV2NativeWitnessFile(path string, owner linuxgate.OwnerConfig, denyBRead bool) ([]byte, error) {
	if err := validateLinuxV2NativeWitnessPath(path); err != nil {
		return nil, err
	}
	if err := verifyLinuxWitnessPathAncestors(path, owner.AUID); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.New("open root-controlled fixture file")
	}
	file := os.NewFile(uintptr(fd), "linux-owner-witness-fixture")
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("wrap root-controlled fixture file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, errors.New("stat root-controlled fixture file")
	}
	identity, err := linuxpreflight.FileIdentity(info)
	if err != nil || !info.Mode().IsRegular() || identity.UID != 0 || identity.Mode&0022 != 0 || info.Size() < 0 || info.Size() > linuxV2NativeWitnessRequestMax {
		return nil, errors.New("fixture file must be a bounded root-owned non-writable regular file")
	}
	if denyBRead {
		bAccount, lookupErr := user.LookupId(strconv.FormatUint(uint64(owner.BUID), 10))
		if lookupErr != nil {
			return nil, errors.New("lookup fixed B account for private request validation")
		}
		bSubject, subjectErr := linuxpreflight.ACLSubjectForAccount(bAccount)
		if subjectErr != nil || linuxpreflight.VerifyEffectiveAccess(path, bSubject, 0, 7) != nil {
			return nil, errors.New("root-controlled claim/request fixture must be unreadable and unwritable by B")
		}
	}
	contents, err := io.ReadAll(io.LimitReader(file, linuxV2NativeWitnessRequestMax+1))
	if err != nil || len(contents) > linuxV2NativeWitnessRequestMax {
		return nil, errors.New("read bounded root-controlled fixture file")
	}
	return contents, nil
}

func verifyLinuxWitnessPathAncestors(path string, aUID uint32) error {
	rootInfo, err := linuxpreflight.LstatCanonicalPath(linuxV2NativeOwnerWitnessRoot)
	if err != nil {
		return errors.New("fixed owner witness root is unavailable or not canonical")
	}
	rootIdentity, err := linuxpreflight.FileIdentity(rootInfo)
	if err != nil || !rootInfo.IsDir() || rootIdentity.UID != 0 || rootIdentity.Mode&0022 != 0 {
		return errors.New("fixed owner witness root must be root-owned and non-writable")
	}
	current := filepath.Dir(path)
	for current != linuxV2NativeOwnerWitnessRoot {
		info, statErr := linuxpreflight.LstatCanonicalPath(current)
		if statErr != nil {
			return errors.New("fixture parent directory is unavailable or not canonical")
		}
		identity, identityErr := linuxpreflight.FileIdentity(info)
		if identityErr != nil || !info.IsDir() || (identity.UID != 0 && identity.UID != aUID) || identity.Mode&0022 != 0 {
			return errors.New("fixture parent directory is not controlled by root or A")
		}
		parent := filepath.Dir(current)
		if parent == current {
			return errors.New("fixture path escaped the fixed owner witness root")
		}
		current = parent
	}
	return nil
}

func validateLinuxV2NativeWitnessConfig(value config.Config, owner linuxgate.OwnerConfig) error {
	if err := value.Validate(); err != nil {
		return fmt.Errorf("validate strict owner witness config: %w", err)
	}
	if value.Runtime.HarnessKind != config.RuntimeHarnessPi && value.Runtime.HarnessKind != config.RuntimeHarnessOpenCode &&
		value.Runtime.HarnessKind != config.RuntimeHarnessCodex && value.Runtime.HarnessKind != config.RuntimeHarnessClaudeCode {
		return errors.New("owner witness config must select pinned Pi, OpenCode, Codex, or Claude Code")
	}
	if value.Runtime.HarnessKind == config.RuntimeHarnessPi && value.Runtime.HarnessVersion != pi.TestedVersion ||
		value.Runtime.HarnessKind == config.RuntimeHarnessOpenCode && value.Runtime.HarnessVersion != opencode.TestedVersion ||
		value.Runtime.HarnessKind == config.RuntimeHarnessCodex && value.Runtime.HarnessVersion != codex.TestedVersion ||
		value.Runtime.HarnessKind == config.RuntimeHarnessClaudeCode && value.Runtime.HarnessVersion != claude.TestedVersion {
		return errors.New("owner witness config native harness version differs from the tested release")
	}
	profile := value.AgentProfiles[value.Runtime.AgentProfile]
	if value.Runtime.AdapterVersion == "legacy" || value.Runtime.AdapterProtocolVersion <= 0 ||
		!filepath.IsAbs(profile.Command) || filepath.Clean(profile.Command) != profile.Command {
		return errors.New("owner witness requires an absolute native command and explicit adapter metadata")
	}
	if value.LinuxOwnerCgroupMount == "" || value.LinuxOwnerDelegatedPath == "" || value.LinuxOwnerSocket == "" {
		return errors.New("owner witness requires an installed delegated cgroup-v2 parent and authenticated anchor socket")
	}
	for _, name := range profile.EnvAllowlist {
		if name != linuxV2NativeOwnerWitnessHookEnv {
			return errors.New("owner witness native environment may allowlist only the non-secret test hook marker root")
		}
	}
	workspaceBinding := value.Workspaces[value.Runtime.Workspace]
	if workspaceBinding.Policy != config.WorkspacePolicyGitCloneV2 || workspaceBinding.Path != "" || workspaceBinding.Ref != "" {
		return errors.New("owner witness requires the B-owned git_clone_v2 workspace policy")
	}
	if err := validateLinuxV2NativeWitnessStateDirectoryPath(value.StateDir, owner); err != nil {
		return fmt.Errorf("owner witness StateDir is not the installed test StateDir: %w", err)
	}
	for _, path := range []string{workspaceBinding.Repository, workspaceBinding.SeedRoot, workspaceBinding.Root} {
		if err := validateLinuxV2NativeWitnessPath(path); err != nil {
			return fmt.Errorf("owner witness data path is outside its test root: %w", err)
		}
	}
	if value.Runtime.HarnessKind == config.RuntimeHarnessPi {
		if err := pi.ValidateRPCProfileArgs(profile.Args); err != nil {
			return fmt.Errorf("validate pinned Pi RPC profile: %w", err)
		}
		if err := pi.ValidateProviderBridgeProfileArgs(profile.Args); err != nil {
			return fmt.Errorf("validate pinned Pi provider bridge profile: %w", err)
		}
		if profile.ProviderAccess {
			if value.PiProviderExtensionDir == "" {
				return errors.New("Pi provider access requires the configured extension share")
			}
			if err := validateLinuxV2NativeWitnessPath(value.PiProviderExtensionDir); err != nil {
				return fmt.Errorf("Pi extension share is outside owner witness root: %w", err)
			}
			if value.PiProviderExtensionGroupID != owner.BGID {
				return errors.New("Pi provider extension group differs from the trusted fixed-B primary group")
			}
		}
	} else {
		if profile.ProviderAccess || len(profile.Args) != 0 {
			return errors.New("non-Pi owner witness cannot enable Pi broker access or unverified argv")
		}
	}
	if owner.Validate() != nil || owner.AUID == 0 || owner.BUID == 0 || owner.AUID == owner.BUID || owner.BGID == 0 {
		return errors.New("installed owner configuration is incomplete for the native witness")
	}
	return nil
}

func populateTrustedLinuxWitnessPiExtensionGroup(value *config.Config, owner linuxgate.OwnerConfig) error {
	if value == nil || owner.Validate() != nil || owner.BGID == 0 {
		return errors.New("trusted installed B primary group is unavailable")
	}
	value.PiProviderExtensionGroupID = owner.BGID
	return verifyTrustedLinuxWitnessPiExtensionGroup(*value, owner)
}

func validateLinuxV2NativeWitnessInstalledOwner(owner linuxgate.OwnerConfig, uid, euid, gid, egid uint32) error {
	if owner.Validate() != nil {
		return errors.New("trusted installed Linux A/B owner config is invalid")
	}
	return linuxpreflight.VerifyOwnerIdentity(owner, uid, euid, gid, egid)
}

func verifyTrustedLinuxWitnessPiExtensionGroup(value config.Config, owner linuxgate.OwnerConfig) error {
	if owner.Validate() != nil || owner.BGID == 0 || value.PiProviderExtensionGroupID != owner.BGID {
		return errors.New("Pi provider extension share group differs from the trusted fixed-B primary GID")
	}
	return nil
}

func validateLinuxV2NativeWitnessRequest(request linuxV2NativeWitnessRequest, value config.Config, owner linuxgate.OwnerConfig) error {
	if request.Version != 1 || request.RunKey.RunID == "" || len(request.RunKey.RunID) > 128 ||
		request.RunKey.Generation <= 0 || request.Claim.RunID != request.RunKey.RunID ||
		request.Claim.Generation != request.RunKey.Generation || request.Fence.Generation != request.RunKey.Generation ||
		request.Fence.RuntimeID == "" || len(request.Fence.RuntimeID) > 256 || request.Fence.RuntimeEpoch <= 0 ||
		request.Fence.ClaimID == "" || request.Fence.ClaimID != request.Claim.ClaimID ||
		request.Fence.LeaseToken == "" || len(request.Fence.LeaseToken) > 8192 || request.Fence.LeaseToken != request.Claim.LeaseToken ||
		request.Claim.TaskID == "" || request.Claim.LeaseRemainingMS <= 0 || request.Claim.LeaseExpiresAt.IsZero() ||
		request.Claim.HarnessSessionID != nil || request.Claim.HarnessBindingID != nil {
		return errors.New("owner witness request lacks an exact Control ClaimResponse, RunKey, or fence")
	}
	if request.ReplayRequired && request.Case != "stage_replay" {
		return errors.New("replay_required is restricted to the opt-in stage-replay owner witness")
	}
	if strings.IndexByte(request.RunKey.RunID, 0) >= 0 || strings.IndexByte(request.Fence.RuntimeID, 0) >= 0 ||
		strings.IndexByte(request.Fence.ClaimID, 0) >= 0 || strings.IndexByte(request.Fence.LeaseToken, 0) >= 0 ||
		request.Claim.LeaseRemainingMS > int64((24*time.Hour)/time.Millisecond) {
		return errors.New("owner witness claim or fence contains an invalid bounded identity")
	}
	if request.Harness != value.Runtime.HarnessKind || request.Subject.Validate() != nil ||
		request.Subject.ResourceID != value.Runtime.RepositoryResourceID ||
		request.Claim.Work.AgentProfile != value.Runtime.AgentProfile || request.Claim.Work.Workspace != value.Runtime.Workspace ||
		strings.TrimSpace(request.Claim.Work.Goal) == "" {
		return errors.New("owner witness claim Work, Subject, resource, and runtime configuration do not match")
	}
	if !linuxV2NativeWitnessCaseMatches(request.Case, request.Harness) {
		return errors.New("owner witness case does not match its configured native harness")
	}
	if (request.Case == "helper_sigkill_detached_child" || request.Case == "daemon_sigkill_helper_survives_detached_child") &&
		request.Barrier.HoldAfter != linuxV2NativeWitnessTurnStage {
		return errors.New("detached-child crash witness requires a native_turn_started barrier")
	}
	if request.Case == "stage_replay" && request.Barrier.HoldAfter == "none" {
		return errors.New("stage_replay requires one exact held crash boundary")
	}
	if request.Harness == config.RuntimeHarnessOpenCode && request.Barrier.HoldAfter == linuxV2NativeWitnessTurnStage {
		return errors.New("OpenCode owner witness has no native turn stage; use an exact Open/health or stop barrier")
	}
	if request.Barrier.TimeoutSeconds <= 0 || request.Barrier.TimeoutSeconds > linuxV2NativeOwnerWitnessTimeoutMax ||
		!linuxV2NativeWitnessHoldSupported(request.Barrier.HoldAfter) {
		return errors.New("owner witness barrier stage or timeout is invalid")
	}
	if request.DropAckAfter != "" && (request.Case != "stage_replay" ||
		request.DropAckAfter != request.Barrier.HoldAfter || !linuxV2NativeWitnessAckLossSupported(request.DropAckAfter)) {
		return errors.New("drop_ack_after requires one exact supported StageReplay ACK boundary and matching hold_after")
	}
	if request.Barrier.HoldAfter == linuxV2NativeWitnessLeaseStage && request.Barrier.TimeoutSeconds != linuxV2NativeOwnerWitnessTimeoutMax {
		return errors.New("Runner initial-lease barrier requires its fixed 30-second timeout")
	}
	if err := validateLinuxV2NativeWitnessPath(request.Barrier.Directory); err != nil ||
		request.Barrier.ReleaseFile != "" && request.Barrier.ReleaseFile != filepath.Join(request.Barrier.Directory, "release") {
		return errors.New("owner witness barrier paths are invalid")
	}
	if request.Barrier.HoldAfter == "none" && request.Barrier.ReleaseFile != "" ||
		request.Barrier.HoldAfter != "none" && request.Barrier.ReleaseFile == "" {
		return errors.New("owner witness release file does not match its bounded hold stage")
	}
	if request.Harness == config.RuntimeHarnessPi {
		profileAllowsProvider := value.AgentProfiles[value.Runtime.AgentProfile].ProviderAccess
		requiresProvider := request.Case == "pi_provider_action" || request.Case == "helper_sigkill_detached_child" ||
			request.Case == "daemon_sigkill_helper_survives_detached_child"
		if requiresProvider {
			if len(request.Claim.Work.RequiredCapabilities) != 1 || !request.Claim.Work.RequiredCapabilities["provider_access"] {
				return errors.New("Pi provider witness claim must require only provider_access")
			}
		} else if len(request.Claim.Work.RequiredCapabilities) != 0 {
			return errors.New("stage replay claim must not require native or provider capabilities")
		}
		if requiresProvider && (!profileAllowsProvider || request.Claim.ProviderAccess == nil) {
			return errors.New("Pi action witness requires the authentic claim-scoped Control provider access")
		}
		if request.Claim.ProviderAccess != nil {
			if !profileAllowsProvider {
				return errors.New("Pi ClaimResponse carries provider authority not enabled by its pinned profile")
			}
			access := request.Claim.ProviderAccess
			if access.Token == "" || strings.Contains(request.Claim.Work.Goal, access.Token) ||
				bytes.Contains(request.Claim.Work.Input, []byte(access.Token)) {
				return errors.New("provider access credential is missing or duplicated in persistable Work data")
			}
			for _, argument := range value.AgentProfiles[value.Runtime.AgentProfile].Args {
				if strings.Contains(argument, access.Token) {
					return errors.New("provider access credential is present in native argv configuration")
				}
			}
			if access.Path != "/api/v1/provider-actions" || strings.TrimSpace(access.Token) == "" || len(access.Token) > 8192 || len(access.Grants) != 1 {
				return errors.New("Pi owner witness provider access is not a bounded claim-scoped broker capability")
			}
			grant := access.Grants[0]
			if grant.ResourceID != request.Subject.ResourceID || grant.Provider != "github" || grant.Kind != "repository" ||
				len(grant.Operations) != 1 || grant.Operations[0] != "resource.sync" {
				return errors.New("Pi owner witness token does not grant exactly resource.sync for the exact repository")
			}
		}
	} else if request.Claim.ProviderAccess != nil {
		return errors.New("non-Pi owner witness must not receive Pi provider bridge authority")
	} else if len(request.Claim.Work.RequiredCapabilities) != 0 {
		return errors.New("non-Pi owner witness claim must not require native/provider capability promotion")
	}
	if owner.BUID == 0 || owner.BGID == 0 || value.Runtime.RepositoryResourceID != request.Subject.ResourceID {
		return errors.New("owner witness does not match the installed B/resource identity")
	}
	return nil
}

func linuxV2NativeWitnessCaseMatches(testCase, harnessKind string) bool {
	switch testCase {
	case "stage_replay":
		return harnessKind == config.RuntimeHarnessPi || harnessKind == config.RuntimeHarnessOpenCode ||
			harnessKind == config.RuntimeHarnessCodex || harnessKind == config.RuntimeHarnessClaudeCode
	case "pi_provider_action", "helper_sigkill_detached_child", "daemon_sigkill_helper_survives_detached_child":
		return harnessKind == config.RuntimeHarnessPi
	case "opencode_native_health", "wsl2_denial":
		return harnessKind == config.RuntimeHarnessOpenCode
	case "codex_native_turn":
		return harnessKind == config.RuntimeHarnessCodex
	case "codex_containment":
		return harnessKind == config.RuntimeHarnessCodex
	case "claude_containment":
		return harnessKind == config.RuntimeHarnessClaudeCode
	default:
		return false
	}
}

func linuxV2NativeWitnessHoldSupported(stage string) bool {
	switch stage {
	case "none", linuxV2NativeWitnessReserveStage, linuxV2NativeWitnessCreateStage, linuxV2NativeWitnessLeafStage,
		linuxV2NativeWitnessHelperStage, linuxV2NativeWitnessLauncherStage, linuxV2NativeWitnessGateStage,
		linuxV2NativeWitnessPrepareStage, linuxV2NativeWitnessCommitStage, linuxV2NativeWitnessLeaseStage,
		linuxV2NativeWitnessCheckoutStage, linuxV2NativeWitnessReleaseStage, linuxV2NativeWitnessTurnStage,
		linuxV2NativeWitnessStopReceiptStage, linuxV2NativeWitnessLeafRemovedStage, linuxV2NativeWitnessClearedStage:
		return true
	default:
		return false
	}
}

func linuxV2NativeWitnessAckLossSupported(stage string) bool {
	// The ack-stage vocabulary is owned by execution: deriving membership from that single
	// source keeps request validation, the drop seam and release acceptance from drifting.
	return slices.Contains(execution.LinuxV2AckStages[:], stage)
}

func linuxV2NativeWitnessHelperDropSupported(operation string) bool {
	switch operation {
	case "stop", "ack-stop-receipt", "launcher-ready":
		return true
	default:
		return false
	}
}

func validateLinuxV2NativeWitnessStateDirectory(path string, owner linuxgate.OwnerConfig) error {
	if err := validateLinuxV2NativeWitnessStateDirectoryPath(path, owner); err != nil {
		return fmt.Errorf("validate installed owner witness StateDir: %w", err)
	}
	info, err := linuxpreflight.LstatCanonicalPath(path)
	if err != nil {
		return fmt.Errorf("inspect A-private owner witness StateDir: %w", err)
	}
	identity, err := linuxpreflight.FileIdentity(info)
	if err != nil || !info.IsDir() || identity.UID != owner.AUID || identity.GID != owner.AGID || identity.Mode&07777 != 0o700 {
		return errors.New("owner witness StateDir must be a private 0700 directory owned by A")
	}
	if err := linuxpreflight.VerifyOwnerStateDirBinding(path, owner); err != nil {
		return fmt.Errorf("pin StateDir to root-installed owner authority: %w", err)
	}
	accounts, err := linuxpreflight.VerifyOwnerAccounts(owner)
	if err != nil {
		return err
	}
	if err := linuxpreflight.VerifyTrustedPathAncestors(path, owner.AUID, owner.AGID, &accounts.BSubject); err != nil {
		return fmt.Errorf("verify owner witness StateDir ancestors before Store open: %w", err)
	}
	if err := linuxpreflight.VerifyEffectiveAccess(path, accounts.ASubject, 7, 0); err != nil {
		return fmt.Errorf("A cannot manage owner witness StateDir before Store open: %w", err)
	}
	if err := linuxpreflight.VerifyEffectiveAccess(path, accounts.BSubject, 0, 7); err != nil {
		return fmt.Errorf("fixed B can access owner witness StateDir before Store open: %w", err)
	}
	if err := linuxpreflight.VerifyDefaultAccess(path, accounts.BSubject, 0, 7); err != nil {
		return fmt.Errorf("future owner witness StateDir entries may be accessible to fixed B: %w", err)
	}
	if err := linuxpreflight.VerifyNoUntrustedACLWrite(path, []uint32{0, owner.AUID}, []uint32{owner.AGID}, true); err != nil {
		return fmt.Errorf("owner witness StateDir is changeable by an untrusted identity: %w", err)
	}
	return nil
}

func verifyLinuxV2NativeWitnessHookRoot(path string, owner linuxgate.OwnerConfig) error {
	if err := validateLinuxV2NativeWitnessPath(path); err != nil {
		return fmt.Errorf("native hook marker root is outside the owner witness root: %w", err)
	}
	info, err := linuxpreflight.LstatCanonicalPath(path)
	if err != nil {
		return fmt.Errorf("inspect native hook marker root: %w", err)
	}
	identity, err := linuxpreflight.FileIdentity(info)
	if err != nil || !info.IsDir() || identity.UID != owner.AUID || identity.GID != owner.BGID || identity.Mode&07777 != 0o2770 {
		return errors.New("native hook marker root must be the isolated A-owned/B-group 2770 fixture directory")
	}
	return nil
}

func linuxV2WitnessWorkEqual(left, right protocol.Work) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	leftCanonical, leftErr := protocol.CanonicalizeJSON(leftJSON)
	rightCanonical, rightErr := protocol.CanonicalizeJSON(rightJSON)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftCanonical, rightCanonical)
}
