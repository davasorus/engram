package mcp_test

import (
	"context"
	"iter"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// fullStoreDefaults supplies the expanded core.Store methods that most MCP
// adapter tests do not exercise. Embed it and override only the operations a
// test cares about.
type fullStoreDefaults struct{}

func (fullStoreDefaults) SearchTitles(context.Context, string, string, int) ([]core.TitleEntry, error) {
	return nil, nil
}
func (fullStoreDefaults) Ping(context.Context) error { return nil }
func (fullStoreDefaults) ExportSnapshot(context.Context, core.ExportRequest) iter.Seq2[core.ExportBatch, error] {
	return func(yield func(core.ExportBatch, error) bool) {}
}
func (fullStoreDefaults) CheckVersion(context.Context, string, core.NoteVersion) error {
	return nil
}
func (fullStoreDefaults) ResolveEmbeddingState(context.Context, string) (core.EmbeddingState, error) {
	return core.EmbeddingState{}, nil
}
func (fullStoreDefaults) UpdateVector(context.Context, core.Note) (bool, error) {
	return true, nil
}
func (fullStoreDefaults) ListRevisions(context.Context, string, int) ([]core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (fullStoreDefaults) ListRevisionsBefore(context.Context, string, int64, int) ([]core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (fullStoreDefaults) ListRevisionsAfter(context.Context, string, int64, int) ([]core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (fullStoreDefaults) GetRevision(context.Context, string, int64) (*core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (fullStoreDefaults) ListTombstones(context.Context, int) ([]core.Tombstone, error) {
	return nil, core.ErrNotConfigured
}
func (fullStoreDefaults) ListTombstonesAfter(context.Context, string, int) ([]core.Tombstone, error) {
	return nil, core.ErrNotConfigured
}
func (fullStoreDefaults) GetTombstone(context.Context, string) (*core.Tombstone, error) {
	return nil, core.ErrNotConfigured
}
func (fullStoreDefaults) PurgeRevisions(context.Context, time.Time) (int, error) {
	return 0, core.ErrNotConfigured
}
func (fullStoreDefaults) CountPurgeRevisions(context.Context, time.Time) (int, error) {
	return 0, core.ErrNotConfigured
}
func (fullStoreDefaults) ReplaceHistory(context.Context, string, []core.Revision, *core.Tombstone) error {
	return core.ErrNotConfigured
}
