package state

import (
	"errors"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

// LinuxCgroupReservation is the single RunJournal's v2 run-leaf creation and
// producer-fencing record. Its key/fence are inherited from the enclosing
// journal. Parent and leaf name are immutable reservation intent; matching
// path/inode fields never recreate authority after all live pins are lost.
// AbortProof is an exact pre-effect no-target tombstone, not a stop receipt;
// retaining it makes lost abort-write responses replayable without making the
// aborted leaf a pending containment owner.
type LinuxCgroupReservation struct {
	Version          int                                 `json:"version"`
	LaunchToken      string                              `json:"launch_token"`
	Secret           string                              `json:"secret"`
	PipeToken        string                              `json:"pipe_token"`
	JobID            string                              `json:"job_id"`
	OwnerUID         uint32                              `json:"owner_uid"`
	LauncherUID      uint32                              `json:"launcher_uid"`
	RecoveryEndpoint string                              `json:"recovery_endpoint"`
	Parent           authority.LinuxCgroupParentIdentity `json:"parent"`
	LeafName         string                              `json:"leaf_name"`
	CreateStarted    bool                                `json:"create_started,omitempty"`
	// LauncherGrantPossible is set and fsynced before the grant can reach the
	// root launcher. Once true, the no-target abort path is permanently closed.
	LauncherGrantPossible bool                                        `json:"launcher_grant_possible,omitempty"`
	LeafIdentity          *authority.LinuxCgroupIdentity              `json:"leaf_identity,omitempty"`
	Anchor                authority.LinuxCgroupProcessIdentity        `json:"anchor"`
	Helper                *authority.LinuxCgroupProcessIdentity       `json:"helper,omitempty"`
	Launcher              *authority.LinuxCgroupProcessIdentity       `json:"launcher,omitempty"`
	LauncherExit          *authority.LinuxCgroupExitProof             `json:"launcher_exit,omitempty"`
	Gate                  *authority.LinuxCgroupGateIdentity          `json:"gate,omitempty"`
	HelperExit            *authority.LinuxCgroupExitProof             `json:"helper_exit,omitempty"`
	Mirror                *authority.LinuxCgroupProcessIdentity       `json:"mirror,omitempty"`
	AbortProof            *authority.LinuxCgroupReservationAbortProof `json:"abort_proof,omitempty"`
	PreGateStopReceipt    *authority.LinuxCgroupPreGateStopReceipt    `json:"pre_gate_stop_receipt,omitempty"`
}

const LinuxCgroupReservationVersion = 2

func exactCgroupMutationStage(journal *RunJournal, expected, after LinuxCgroupReservation) (bool, error) {
	if !journal.hasClaimGrant() || journal.LocalState == "cleanup_pending" || journal.ContainmentCgroup == nil ||
		expected.AbortProof != nil || expected.PreGateStopReceipt != nil {
		return false, errors.New("Linux cgroup reservation is not mutable")
	}
	if err := after.Validate(); err != nil {
		return false, err
	}
	current := journal.ContainmentCgroup
	if current.Equal(after) {
		return true, nil
	}
	if current.Equal(expected) {
		return false, nil
	}
	return false, errors.New("Linux cgroup reservation compare-and-set mismatch")
}

// ReserveLinuxCgroup durably reserves the immutable run leaf before any mkdir
// or producer launch. Exact retries write the same journal again, including a
// fresh filesystem persistence barrier after an unknown earlier result, only
// while the target Control lease and lifecycle remain effect-ready. The
// caller's current fence and App-attested foreign owners are checked atomically
// with the cross-RunKey journal scan and this reservation CAS.
func (store *Store) ReserveLinuxCgroup(key RunKey, fence protocol.Fence, reservation LinuxCgroupReservation, liveOwners map[RunKey]protocol.Fence) (RunJournal, error) {
	if err := requireLinuxV2NativeAdmissionPlatform(); err != nil {
		return RunJournal{}, err
	}
	if err := reservation.Validate(); err != nil {
		return RunJournal{}, err
	}
	if reservation.CreateStarted || reservation.LeafIdentity != nil || reservation.Helper != nil ||
		reservation.Launcher != nil || reservation.LauncherExit != nil || reservation.Gate != nil ||
		reservation.HelperExit != nil || reservation.AbortProof != nil || reservation.PreGateStopReceipt != nil ||
		reservation.Mirror == nil {
		return RunJournal{}, errors.New("Linux cgroup reservation must precede creation")
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		if !journal.hasClaimGrant() {
			return errors.New("journal has no claim grant")
		}
		if journal.Fence() != fence || !validLinuxV2AdmissionFence(key, fence) {
			return errors.New("Linux cgroup reservation RunKey/fence is stale")
		}
		if err := store.checkLinuxV2NativeAdmissionLocked(*journal, key, fence, time.Now(), liveOwners, &reservation, nil); err != nil {
			return err
		}
		if journal.LinuxCloneAbortPending || journal.LinuxCloneAbortProof != nil {
			return errors.New("Linux cgroup reservation is fenced by clone abort")
		}
		if journal.LocalState == "cleanup_pending" || journal.HasProcessDetails() ||
			journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil ||
			journal.ContainmentScans != nil || journal.ContainmentUnproven || journal.ContainmentCgroupReleaseProof != nil ||
			journal.ContainmentCgroupPreGateReleaseProof != nil {
			return errors.New("Linux cgroup reservation conflicts with existing containment")
		}
		if journal.ContainmentCgroup != nil {
			if journal.ContainmentCgroup.Equal(reservation) {
				return nil
			}
			return errors.New("Linux cgroup reservation conflicts with journal")
		}
		cloned := reservation.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// MarkLinuxCgroupCreateStarted commits the before-mkdir creation intent.
// Replaying its exact pre-state after an unknown write performs another fsync
// barrier only while the target Control lease and lifecycle remain effect-ready;
// no later stage can be inferred from the flag alone. The reserved daemon mirror
// identity remains present here; it is not a cgroup producer grant and does not
// make the leaf exist.
func (store *Store) MarkLinuxCgroupCreateStarted(key RunKey, fence protocol.Fence, expected LinuxCgroupReservation, liveOwners map[RunKey]protocol.Fence) (RunJournal, error) {
	if err := requireLinuxV2NativeAdmissionPlatform(); err != nil {
		return RunJournal{}, err
	}
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if expected.CreateStarted || expected.LeafIdentity != nil || expected.Helper != nil ||
		expected.Launcher != nil || expected.LauncherExit != nil || expected.Gate != nil ||
		expected.HelperExit != nil {
		return RunJournal{}, errors.New("Linux cgroup creation intent expected value is invalid")
	}
	staleFence := errors.New("Linux cgroup creation RunKey/fence is stale")
	return store.mutateJournalCAS(key, fence, staleFence, func(journal *RunJournal) error {
		if !validLinuxV2AdmissionFence(key, fence) {
			return staleFence
		}
		if err := store.checkLinuxV2NativeAdmissionLocked(*journal, key, fence, time.Now(), liveOwners, nil, nil); err != nil {
			return err
		}
		after := expected.Clone()
		after.CreateStarted = true
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// BindLinuxCgroupLeaf records the first measured leaf object identity after a
// successful durable creation intent. It never adopts an already-bound or
// path-reopened leaf with a different object identity. The caller must invoke
// it only while the measured directory is still pinned through uninterrupted
// A-owned FD provenance; matching a path/stat after all pins are lost is not
// evidence that this reservation created that object.
func (store *Store) BindLinuxCgroupLeaf(key RunKey, expected LinuxCgroupReservation, measured authority.LinuxCgroupIdentity) (RunJournal, error) {
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if err := measured.Validate(); err != nil {
		return RunJournal{}, err
	}
	if !expected.CreateStarted || measured.LeafName != expected.LeafName || !measured.Parent.Equal(expected.Parent) {
		return RunJournal{}, errors.New("measured Linux cgroup leaf does not match reservation")
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		if expected.LeafIdentity != nil || expected.Helper != nil || expected.Launcher != nil || expected.Gate != nil {
			return errors.New("Linux cgroup leaf must bind before its producers")
		}
		leaf := measured
		after := expected.Clone()
		after.LeafIdentity = &leaf
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// BindLinuxCgroupHelper records the exact UID-A helper identity after the
// daemon and helper have independently pinned the measured leaf.
func (store *Store) BindLinuxCgroupHelper(key RunKey, expected LinuxCgroupReservation, helper authority.LinuxCgroupProcessIdentity) (RunJournal, error) {
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if err := helper.Validate(); err != nil {
		return RunJournal{}, err
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		if expected.LeafIdentity == nil || expected.Helper != nil || expected.Launcher != nil || expected.Gate != nil ||
			expected.AbortProof != nil || expected.PreGateStopReceipt != nil || journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil {
			return errors.New("Linux cgroup helper bind is out of order")
		}
		bound := helper
		after := expected.Clone()
		after.Helper = &bound
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// BindLinuxCgroupLauncher records the exact root-launcher process before that
// producer can receive or act on a run grant.
func (store *Store) BindLinuxCgroupLauncher(key RunKey, expected LinuxCgroupReservation, launcher authority.LinuxCgroupProcessIdentity) (RunJournal, error) {
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if err := launcher.Validate(); err != nil {
		return RunJournal{}, err
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		if expected.LeafIdentity == nil || expected.Helper == nil || expected.Launcher != nil || expected.LauncherExit != nil || expected.Gate != nil ||
			journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil {
			return errors.New("Linux cgroup launcher bind is out of order")
		}
		bound := launcher
		after := expected.Clone()
		after.Launcher = &bound
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// ArmLinuxCgroupLauncherGrant durably records that an external grant may now
// reach the exact bound launcher. Callers must replay this exact CAS and obtain
// a successful persistence barrier before sending the grant; expired or
// otherwise effect-ineligible targets cannot use replay to send it. After this
// point the no-target abort path is closed even if the launcher later exits.
func (store *Store) ArmLinuxCgroupLauncherGrant(key RunKey, fence protocol.Fence, expected LinuxCgroupReservation, liveOwners map[RunKey]protocol.Fence) (RunJournal, error) {
	if err := requireLinuxV2NativeAdmissionPlatform(); err != nil {
		return RunJournal{}, err
	}
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if expected.Launcher == nil || expected.LauncherGrantPossible || expected.LauncherExit != nil || expected.Gate != nil ||
		expected.AbortProof != nil {
		return RunJournal{}, errors.New("Linux cgroup launcher grant expected value is invalid")
	}
	staleFence := errors.New("Linux cgroup launcher grant RunKey/fence is stale")
	return store.mutateJournalCAS(key, fence, staleFence, func(journal *RunJournal) error {
		if !validLinuxV2AdmissionFence(key, fence) {
			return staleFence
		}
		if err := store.checkLinuxV2NativeAdmissionLocked(*journal, key, fence, time.Now(), liveOwners, nil, nil); err != nil {
			return err
		}
		if journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil || journal.ContainmentCgroup == nil {
			return errors.New("Linux cgroup launcher grant has no pending reservation")
		}
		after := expected.Clone()
		after.LauncherGrantPossible = true
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// RecordLinuxCgroupLauncherExit persists the anchor's exact wait/reap witness
// before gate binding or handoff preparation may advance.
func (store *Store) RecordLinuxCgroupLauncherExit(key RunKey, expected LinuxCgroupReservation, proof authority.LinuxCgroupExitProof) (RunJournal, error) {
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if err := proof.Validate(); err != nil {
		return RunJournal{}, err
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		if expected.Launcher == nil || expected.Helper == nil || expected.LauncherExit != nil ||
			!proof.ValidForOwnedDescendant(*expected.Launcher, *expected.Helper, expected.Anchor, expected.HelperExit) {
			return errors.New("Linux cgroup launcher exit proof does not match producer")
		}
		copy := proof
		after := expected.Clone()
		after.LauncherExit = &copy
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// BindLinuxCgroupGate records the trusted A gate born in the bound leaf after
// the exact root-launcher wait has been durably acknowledged.
func (store *Store) BindLinuxCgroupGate(key RunKey, expected LinuxCgroupReservation, gate authority.LinuxCgroupGateIdentity) (RunJournal, error) {
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if err := gate.Validate(); err != nil {
		return RunJournal{}, err
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		if expected.LeafIdentity == nil || expected.Helper == nil ||
			expected.LauncherExit == nil || expected.Gate != nil ||
			!gate.Cgroup.Equal(*expected.LeafIdentity) ||
			journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil {
			return errors.New("Linux cgroup gate bind is out of order")
		}
		copy := gate
		after := expected.Clone()
		after.Gate = &copy
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// RecordLinuxCgroupHelperExit stores the anchor's exact helper wait/reap proof
// for a permitted mirror-takeover receipt. It does not itself prove cgroup stop.
func (store *Store) RecordLinuxCgroupHelperExit(key RunKey, expected LinuxCgroupReservation, proof authority.LinuxCgroupExitProof) (RunJournal, error) {
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if err := proof.Validate(); err != nil {
		return RunJournal{}, err
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		if journal.ContainmentHandoff != nil && journal.ContainmentHandoff.StopReceipt != nil ||
			journal.ContainmentAuthority != nil && journal.ContainmentAuthority.StopReceipt != nil {
			return errors.New("Linux cgroup helper exit cannot follow a durable stop receipt")
		}
		if expected.Helper == nil || expected.HelperExit != nil || !proof.ValidFor(*expected.Helper, expected.Anchor) {
			return errors.New("Linux cgroup helper exit proof does not match producer")
		}
		copy := proof
		after := expected.Clone()
		after.HelperExit = &copy
		replayed, err := exactCgroupMutationStage(journal, expected, after)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
		cloned := after.Clone()
		journal.ContainmentCgroup = &cloned
		return nil
	})
}

// AbortLinuxCgroupReservation records a replayable no-target abort only after
// an independent caller proves the exact parent unchanged, every producer
// fenced, no launcher grant possible and either never-created or exact empty
// leaf removal. It never creates a stop receipt. The tombstone is not pending
// containment but remains until journal deletion so an unknown write can be
// replayed with the same proof and a fresh persistence barrier.
func (store *Store) AbortLinuxCgroupReservation(key RunKey, expected LinuxCgroupReservation, proof authority.LinuxCgroupReservationAbortProof) (RunJournal, error) {
	if err := expected.Validate(); err != nil {
		return RunJournal{}, err
	}
	if err := proof.Validate(); err != nil {
		return RunJournal{}, err
	}
	if !proof.ValidFor(expected.LaunchToken, expected.Parent, expected.LeafName, expected.CreateStarted,
		expected.OwnerUID, expected.Anchor, *expected.Mirror, expected.Helper, expected.Launcher) ||
		expected.AbortProof != nil || expected.PreGateStopReceipt != nil || expected.Gate != nil {
		return RunJournal{}, errors.New("Linux cgroup reservation abort proof does not match a pre-effect owner")
	}
	return store.mutateJournal(key, func(journal *RunJournal) error {
		return applyLinuxCgroupReservationAbort(journal, expected, proof)
	})
}

// AbortNeverCreatedLinuxCgroupReservation records a no-target tombstone when
// the durable before-mkdir CAS was never advanced. The exclusive open Store
// lock and exact RunKey/fence prove that no compliant creator could have
// proceeded past CreateStarted=false; this is not a filesystem observation,
// physical-stop receipt, or authority to remove a cgroup leaf.
func (store *Store) AbortNeverCreatedLinuxCgroupReservation(key RunKey, fence protocol.Fence, expected LinuxCgroupReservation) (RunJournal, error) {
	if err := expected.Validate(); err != nil || expected.CreateStarted || expected.LeafIdentity != nil ||
		expected.Helper != nil || expected.Launcher != nil || expected.LauncherExit != nil || expected.Gate != nil ||
		expected.HelperExit != nil || expected.AbortProof != nil || expected.PreGateStopReceipt != nil ||
		expected.LauncherGrantPossible || expected.Mirror == nil {
		return RunJournal{}, errors.New("Linux cgroup reservation is not a never-created state")
	}
	proof := authority.LinuxCgroupReservationAbortProof{
		Version: authority.LinuxCgroupAbortProofVersion, LaunchToken: expected.LaunchToken,
		Parent: expected.Parent, LeafName: expected.LeafName, CreateStarted: false,
		LeafDisposition: authority.LinuxCgroupAbortLeafNeverCreated, OwnerUID: expected.OwnerUID,
		Anchor: expected.Anchor, Mirror: *expected.Mirror, Witness: expected.Anchor,
		CreatorFenced: true, NoProducerCanAct: true, ParentUnchanged: true, LeafAbsent: true,
		LeafNeverAppeared: false,
	}
	if err := proof.Validate(); err != nil || !linuxCgroupReservationAbortMatches(expected, proof) {
		return RunJournal{}, errors.New("Linux cgroup never-created tombstone is invalid")
	}
	staleFence := errors.New("Linux cgroup never-created abort has a stale RunKey fence")
	return store.mutateJournalCAS(key, fence, staleFence, func(journal *RunJournal) error {
		if !journal.hasClaimGrant() {
			return staleFence
		}
		return applyLinuxCgroupReservationAbort(journal, expected, proof)
	})
}

func applyLinuxCgroupReservationAbort(journal *RunJournal, expected LinuxCgroupReservation, proof authority.LinuxCgroupReservationAbortProof) error {
	if journal.ContainmentCgroup == nil {
		return errors.New("Linux cgroup reservation abort compare-and-set mismatch")
	}
	current := journal.ContainmentCgroup
	if current.AbortProof != nil {
		previous := current.Clone()
		previous.AbortProof = nil
		if previous.Equal(expected) && current.AbortProof.Equal(proof) &&
			journal.ContainmentAuthority == nil && journal.ContainmentHandoff == nil &&
			journal.ContainmentScans == nil && !journal.HasProcessDetails() && !journal.ContainmentUnproven {
			return nil
		}
		return errors.New("Linux cgroup reservation abort replay conflicts with journal")
	}
	if !current.Equal(expected) || journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil ||
		journal.ContainmentScans != nil || journal.HasProcessDetails() || journal.ContainmentUnproven {
		return errors.New("Linux cgroup reservation abort compare-and-set mismatch")
	}
	if !linuxCgroupReservationAbortMatches(*current, proof) {
		return errors.New("Linux cgroup reservation abort has a live or unidentified producer")
	}
	copy := proof.Clone()
	current.AbortProof = &copy
	return nil
}
