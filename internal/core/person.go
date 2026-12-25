package core

import (
	"crypto/sha256"
	"encoding/binary"
)

// PersonNumber is the n of person:<n> for a person_ref (a lower-case UUID
// with hyphens): the first 53 bits of its SHA-256, read as a whole number,
// 0 as 1. The same person_ref gives the same person on any database; 53
// bits survive a browser's JSON. The contract states the rule
// (portal.face_actions.v1, person_ref): don't change it.
func PersonNumber(ref string) int64 {
	sum := sha256.Sum256([]byte(ref))
	return max(1, int64(binary.BigEndian.Uint64(sum[:8])>>11)) // #nosec G115 -- 53 bits
}
