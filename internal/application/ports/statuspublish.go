package ports

import (
	"context"
	"errors"
)

// ErrStatusUnpublished reports that warden could not post its own commit
// status for a note on the remote (#200): the note is published, the
// status a repository may require is not.
var ErrStatusUnpublished = errors.New("warden could not post its status for the published note")

// ErrStatusUnconfirmed reports that the forge shows warden's status as
// success for a commit whose status warden could not confirm it posted
// (#200). It cannot tell whether that success stands for the note on the
// remote: a post without a definite answer, or a note that changed after the
// post when warden's correction failed too (warden ADR 0015 §2.3).
var ErrStatusUnconfirmed = errors.New("the forge shows warden's status as success, which warden did not confirm")

// DefaultBranchStatusConfig reads warden's status setting where `warden
// status publish` reads it (warden ADR 0015 §2.6): the remote default
// branch's current tip, asked of the box's pinned remote, never the
// commit's own config, which a fork can set to another check's name.
type DefaultBranchStatusConfig interface {
	// DefaultBranchStatusContext reads the default branch's tip and warden's
	// status setting there. An error means the tip or its config could not
	// be read.
	DefaultBranchStatusContext(ctx context.Context, repoDir, remote string) (DefaultBranchStatus, error)
}

// DefaultBranchStatus is warden's status setting on one commit of the
// default branch.
type DefaultBranchStatus struct {
	// Tip is the full id of the commit it was read from: the one kiln gives
	// warden as --trusted-anchor, so both read the same config.
	Tip string
	// Context is the context warden posts its status under (status.context,
	// default warden/gate).
	Context string
	// On is whether that config sets status.enabled: true.
	On bool
}

// StatusPublisher posts warden's own commit status for a note already on
// the remote, after warden has verified it (`warden status publish`,
// warden ADR 0015). A republish (#200) and a gate run whose note kiln
// pushed (#355) need it where the repository's warden posts its status,
// because warden posts one only from a gate run that pushed the note itself.
type StatusPublisher interface {
	// CanPublishStatus reports whether this box can ask warden for it: a
	// warden that has the command, the box's pinned remote and its pinned
	// keys. A box that cannot keeps refusing such a republish.
	CanPublishStatus(ctx context.Context) bool
	// PinnedRemote says whether remote, a remote of the clone at repoDir
	// by name, is the box's pinned one: its fetch URL and every push URL.
	// It is asked before the note is pushed, and an error wraps
	// ErrStatusUnpublished without repeating a URL.
	PinnedRemote(ctx context.Context, repoDir, remote string) error
	// PublishStatus asks warden to verify sha's note on remote (a remote
	// of the clone at repoDir, by name, as warden takes it) and post its
	// status, once that remote is the box's pinned one. Warden decides
	// whether and under which context, from the repository's default
	// branch, never the commit's own config. An error wraps
	// ErrStatusUnpublished and carries no word of warden's (#56).
	//
	// anchor, when set, is the full id of the default branch's commit warden
	// reads its status setting from (--trusted-anchor), in place of the
	// remote default branch's current tip.
	PublishStatus(ctx context.Context, repoDir, remote, sha, anchor string) error
}
