package core

import (
	"fmt"
	"sort"
)

// NormalizeRevisionHistory validates a portable revision stream and returns
// it in ascending revision order. A tombstone is required when the final
// revision is a delete, and forbidden otherwise. The same validation is used
// by exact-import stores and dry-run portability checks so both paths reject
// identical malformed histories.
func NormalizeRevisionHistory(noteID string, revisions []Revision, tombstone *Tombstone) ([]Revision, error) {
	if noteID == "" {
		return nil, fmt.Errorf("note id is required")
	}
	if len(revisions) == 0 {
		return nil, fmt.Errorf("history for %q has no revisions", noteID)
	}
	ordered := append([]Revision(nil), revisions...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Revision < ordered[j].Revision })
	seen := make(map[int64]bool, len(ordered))
	for i, rev := range ordered {
		if rev.NoteID != noteID {
			return nil, fmt.Errorf("revision %d belongs to %q, not %q", rev.Revision, rev.NoteID, noteID)
		}
		if rev.Revision <= 0 {
			return nil, fmt.Errorf("revision numbers must be positive")
		}
		if seen[rev.Revision] {
			return nil, fmt.Errorf("duplicate revision %d for %q", rev.Revision, noteID)
		}
		seen[rev.Revision] = true
		switch rev.Op {
		case RevisionCreate, RevisionUpdate, RevisionPatch, RevisionDelete, RevisionRestore:
		default:
			return nil, fmt.Errorf("invalid revision op %q", rev.Op)
		}
		if i > 0 && ordered[i-1].Revision >= rev.Revision {
			return nil, fmt.Errorf("revisions for %q are not strictly increasing", noteID)
		}
	}
	last := ordered[len(ordered)-1]
	if tombstone != nil {
		if tombstone.NoteID != noteID {
			return nil, fmt.Errorf("tombstone belongs to %q, not %q", tombstone.NoteID, noteID)
		}
		if last.Op != RevisionDelete {
			return nil, fmt.Errorf("tombstone for %q does not match final revision op %q", noteID, last.Op)
		}
		if tombstone.Revision != last.Revision {
			return nil, fmt.Errorf("tombstone revision %d does not match final revision %d", tombstone.Revision, last.Revision)
		}
	} else if last.Op == RevisionDelete {
		return nil, fmt.Errorf("deleted revision %d requires a tombstone", last.Revision)
	}
	return ordered, nil
}
