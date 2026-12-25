package store

import "time"

// nextVersion is a published record's version after version (0: its
// first): one more, and at least the time in minutes since 1970. Consumers
// keep the highest version of a key; after a restore from a backup,
// counted on from the number the backup had, the next records would lose
// to those sent before the restore. The database's
// analysis.next_version(v) (migration 00059) is the same rule, for a
// version raised in a statement.
func nextVersion(version int, now time.Time) int {
	return max(version+1, int(now.Unix()/60))
}
