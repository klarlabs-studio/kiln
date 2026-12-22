package retryreq

import (
	"errors"
	"fmt"
)

const (
	writableByOthers = 0o022
	sticky           = 0o1000
)

// judgeDir is the rule for the retry directory itself: a directory (a link
// is not followed), owned by uid, writable by no one else.
func judgeDir(isDir bool, owner int, mode uint32, uid int) error {
	switch {
	case !isDir:
		return errors.New("not a directory (a link is not followed)")
	case owner != uid:
		return fmt.Errorf("owned by uid %d, not the operator's %d", owner, uid)
	case mode&writableByOthers != 0:
		return fmt.Errorf("mode %o: writable by group or others", mode&0o7777)
	}
	return nil
}

// judgeAncestor is the rule for every directory above it: root's or uid's,
// and writable by no one else unless it is root's and sticky (/tmp), where
// no one can rename or remove another's entry.
func judgeAncestor(owner int, mode uint32, uid int) error {
	root := owner == 0
	rootSticky := root && mode&sticky != 0
	switch {
	case !root && owner != uid:
		return fmt.Errorf("is owned by uid %d", owner)
	case mode&writableByOthers != 0 && !rootSticky:
		return fmt.Errorf("(mode %o) is writable by group or others", mode&0o7777)
	}
	return nil
}

// judgeFile is the rule for a request, on the descriptor read: a regular
// file with one link, owned by uid, writable by no one else, and small.
func judgeFile(isRegular bool, links uint64, owner int, mode uint32, size int64, uid int) error {
	switch {
	case !isRegular:
		return errors.New("not a regular file")
	case links != 1:
		return fmt.Errorf("%d links", links)
	case owner != uid:
		return fmt.Errorf("owned by uid %d, not the operator's %d", owner, uid)
	case mode&writableByOthers != 0:
		return fmt.Errorf("mode %o: writable by group or others", mode&0o7777)
	case size > MaxSize:
		return fmt.Errorf("%d bytes, over %d", size, MaxSize)
	}
	return nil
}
