package harness

import "fmt"

// SteerMode reports how a mid-turn instruction reaches a live CLI turn.
type SteerMode string

const (
	// SteerNativeMidTurn is claimable only with a verified turn-bound receipt.
	SteerNativeMidTurn SteerMode = "native_mid_turn"
	// SteerNextTurn queues the instruction for the next turn.
	SteerNextTurn SteerMode = "next_turn"
	// SteerUnsupported rejects mid-turn steering.
	SteerUnsupported SteerMode = "unsupported"
)

// ReadonlyLevel is the strongest read-only enforcement a harness offers.
type ReadonlyLevel string

const (
	ReadonlyOSSandbox ReadonlyLevel = "os_sandbox"
	ReadonlyToolFlag  ReadonlyLevel = "tool_flag_only"
	ReadonlyNone      ReadonlyLevel = "none"
)

// UsageMode is the granularity of usage reporting.
type UsageMode string

const (
	UsageExact      UsageMode = "exact"
	UsageTokensOnly UsageMode = "tokens_only"
	UsageUnknown    UsageMode = "unknown"
)

// Capabilities is the effective capability matrix projected for one CLI.
type Capabilities struct {
	Start               bool          `json:"start"`
	StreamEvents        bool          `json:"stream_events"`
	Cancel              bool          `json:"cancel"`
	SteerMode           SteerMode     `json:"steer_mode"`
	Resume              bool          `json:"resume"`
	ReadonlyEnforcement ReadonlyLevel `json:"readonly_enforcement"`
	LocalCccTarget      bool          `json:"local_ccc_target"`
	ApprovalBridge      bool          `json:"approval_bridge"`
	UsageReporting      UsageMode     `json:"usage_reporting"`
}

// Validate rejects values outside the protocol enums.
func (capabilities Capabilities) Validate() error {
	switch capabilities.SteerMode {
	case SteerNativeMidTurn, SteerNextTurn, SteerUnsupported:
	default:
		return fmt.Errorf("harness: invalid steer_mode %q", capabilities.SteerMode)
	}

	switch capabilities.ReadonlyEnforcement {
	case ReadonlyOSSandbox, ReadonlyToolFlag, ReadonlyNone:
	default:
		return fmt.Errorf("harness: invalid readonly_enforcement %q", capabilities.ReadonlyEnforcement)
	}

	switch capabilities.UsageReporting {
	case UsageExact, UsageTokensOnly, UsageUnknown:
	default:
		return fmt.Errorf("harness: invalid usage_reporting %q", capabilities.UsageReporting)
	}

	return nil
}

// effectiveCapabilities downgrades every claim the probe did not prove. Only
// `start` follows from a successful bounded probe; native_mid_turn is never
// projected before a turn receipt exists.
func effectiveCapabilities(declared Capabilities, installed, probed bool) Capabilities {
	if !installed || !probed {
		return Capabilities{
			SteerMode:           SteerUnsupported,
			ReadonlyEnforcement: ReadonlyNone,
			UsageReporting:      UsageUnknown,
		}
	}

	steer := declared.SteerMode
	if steer == SteerNativeMidTurn {
		steer = SteerNextTurn
	}

	return Capabilities{
		Start:               true,
		StreamEvents:        false,
		Cancel:              false,
		SteerMode:           steer,
		Resume:              declared.Resume,
		ReadonlyEnforcement: declared.ReadonlyEnforcement,
		LocalCccTarget:      false,
		ApprovalBridge:      false,
		UsageReporting:      UsageUnknown,
	}
}

// VerifiedCapabilities lists only what one probe actually established.
type VerifiedCapabilities struct {
	ExecutableResolved bool `json:"executable_resolved"`
	VersionResponded   bool `json:"version_responded"`
	LocalCccResolved   bool `json:"local_ccc_resolved"`
}
