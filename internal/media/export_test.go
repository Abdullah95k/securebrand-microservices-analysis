package media

import "time"

// What the tests check about QR codes mustn't depend on how fast the
// machine is.
func init() { qrLimit = 2 * time.Minute }
