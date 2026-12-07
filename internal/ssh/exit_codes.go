package ssh

// Exit codes for SSH sessions. Scripts branch on them, so the mapping is
// frozen: a value's meaning never changes, and a new meaning takes the next
// free slot. docs/spec/ssh.md "Exit codes" mirrors this.
//
// 5 is reserved and dead: service.requireOwner collapses non-owner reads to
// ErrNotFound so existence cannot leak across identities.
const (
	ExitOK          = 0  // success
	ExitErr         = 1  // generic / unclassified failure
	ExitUsage       = 2  // malformed args, bad verb, parser failure
	ExitAuth        = 3  // identity required (no usable key)
	ExitNotFound    = 4  // not found, including owner-collapsed permission failures
	_               = 5  // reserved, do not reuse
	ExitSybilRefuse = 6  // Sybil per-subnet rate-limit refusal
	ExitBanned      = 7  // key or network on the operator denylist
	ExitRefused     = 8  // upload refused by pre-publish screening
	ExitKeyBusy     = 9  // the key already runs its limit of uploads
	ExitNetworkBusy = 10 // the client's network already runs its limit of uploads
)
