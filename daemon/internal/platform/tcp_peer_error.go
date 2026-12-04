package platform

type tcpPeerStage uint8

const (
	peerInvalidInput tcpPeerStage = iota + 1
	peerStrictIdentity
	peerPIDFD
	peerNamespaces
	peerAcceptedFD
	peerTCPTable
	peerFDInfo
	peerPIDFDGetfd
	peerDuplicateFD
	peerDeadline
)

var tcpPeerStageTokens = [...]string{
	peerInvalidInput:   "invalid_input",
	peerStrictIdentity: "strict_identity",
	peerPIDFD:          "pidfd",
	peerNamespaces:     "namespaces",
	peerAcceptedFD:     "accepted_fd",
	peerTCPTable:       "tcp_table",
	peerFDInfo:         "fdinfo",
	peerPIDFDGetfd:     "pidfd_getfd",
	peerDuplicateFD:    "duplicate_fd",
	peerDeadline:       "deadline",
}

type tcpPeerReason uint8

const (
	peerDenied tcpPeerReason = iota + 1
	peerUnsupported
	peerMismatch
	peerVanished
	peerTimeout
	peerCanceled
	peerIO
	peerMalformed
)

var tcpPeerReasonTokens = [...]string{
	peerDenied:      "denied",
	peerUnsupported: "unsupported",
	peerMismatch:    "mismatch",
	peerVanished:    "vanished",
	peerTimeout:     "timeout",
	peerCanceled:    "canceled",
	peerIO:          "io",
	peerMalformed:   "malformed",
}

// TCPPeerVerificationError adds diagnostic tokens without changing the wrapped error's message.
type TCPPeerVerificationError struct {
	err    error
	stage  tcpPeerStage
	reason tcpPeerReason
}

func (failure *TCPPeerVerificationError) Error() string { return failure.err.Error() }
func (failure *TCPPeerVerificationError) Unwrap() error { return failure.err }

// DiagnosticTokens returns only code-owned tokens, never data from the wrapped error.
func (failure *TCPPeerVerificationError) DiagnosticTokens() (stage, reason string) {
	if failure != nil && int(failure.stage) < len(tcpPeerStageTokens) && int(failure.reason) < len(tcpPeerReasonTokens) {
		stage, reason = tcpPeerStageTokens[failure.stage], tcpPeerReasonTokens[failure.reason]
		if stage != "" && reason != "" {
			return stage, reason
		}
	}
	return "unknown", "unknown"
}

func tcpPeerFailure(stage tcpPeerStage, reason tcpPeerReason, err error) error {
	return &TCPPeerVerificationError{err: err, stage: stage, reason: reason}
}
