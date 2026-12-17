package store

import "context"

// RunLister is a store that lists runs across instances (ADR 0032, item
// 19), for a host whose agents' instances share a prefix. A caller finds it
// by type assertion; a [Reader] alone lists one known instance's runs.
type RunLister interface {
	// RunsByPrefix returns a page of the runs whose instance starts with
	// prefix, as q selects them, and whether more follow it: [Reader.Runs]'s
	// order, cursor, status filter and limits, over those instances. types
	// keeps only runs of those agent types, as q.Status does of those
	// statuses; none keeps all. A q.After that names no run is
	// [ErrNotFound], and one whose instance lacks the prefix [ErrInvalid],
	// as an empty prefix is. A page is assembled from several reads: a run
	// created or changed meanwhile may or may not show it.
	RunsByPrefix(ctx context.Context, prefix string, types []string, q RunQuery) (runs []Run, more bool, err error)

	// RunIDs returns the ID of every run in the store, in no order, in one
	// listing that reads no run record.
	RunIDs(ctx context.Context) ([]string, error)
}

// RecordScanner is a store that reads an execution record entry by entry
// (ADR 0032, item 19), so a caller that wants a few of them never holds the
// whole.
type RecordScanner interface {
	// ScanEntries calls fn with each entry [Reader.Entries] would return, in
	// order, and returns the first error, fn's unchanged. It holds no lock
	// while fn runs, and stops between entries when ctx ends.
	ScanEntries(ctx context.Context, run string, after uint64, fn func(Entry) error) error
}
