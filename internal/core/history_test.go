package core

import (
	"testing"
	"time"
)

func TestNormalizeRevisionHistory(t *testing.T) {
	base := Revision{
		NoteID: "n1", Revision: 1, Op: RevisionCreate,
		Title: "One", Created: time.Unix(1, 0).UTC(), Updated: time.Unix(1, 0).UTC(),
	}
	second := base
	second.Revision = 2
	second.Op = RevisionUpdate
	second.Body = "two"

	ordered, err := NormalizeRevisionHistory("n1", []Revision{second, base}, nil)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(ordered) != 2 || ordered[0].Revision != 1 || ordered[1].Revision != 2 {
		t.Fatalf("ordered = %+v", ordered)
	}

	deleted := second
	deleted.Revision = 3
	deleted.Op = RevisionDelete
	stone := &Tombstone{NoteID: "n1", Revision: 3, Title: "One", DeletedAt: time.Unix(3, 0).UTC()}
	if _, err := NormalizeRevisionHistory("n1", []Revision{base, second, deleted}, nil); err == nil {
		t.Fatal("deleted final revision without tombstone was accepted")
	}
	if _, err := NormalizeRevisionHistory("n1", []Revision{base, second, deleted}, stone); err != nil {
		t.Fatalf("deleted history rejected: %v", err)
	}
	if _, err := NormalizeRevisionHistory("n1", []Revision{base}, stone); err == nil {
		t.Fatal("mismatched tombstone was accepted")
	}

	bad := second
	bad.NoteID = "other"
	if _, err := NormalizeRevisionHistory("n1", []Revision{base, bad}, nil); err == nil {
		t.Fatal("cross-note revision was accepted")
	}
	dup := second
	dup.Revision = 1
	if _, err := NormalizeRevisionHistory("n1", []Revision{base, dup}, nil); err == nil {
		t.Fatal("duplicate revision was accepted")
	}
	badOp := second
	badOp.Op = "rename"
	if _, err := NormalizeRevisionHistory("n1", []Revision{base, badOp}, nil); err == nil {
		t.Fatal("invalid revision op was accepted")
	}
}
