package media

import "time"

// What the tests check about QR codes mustn't depend on how fast the
// machine is.
func init() { qrLimit = 2 * time.Minute }

// WaitCompared waits for the second model's readings under way.
func (w *Worker) WaitCompared() { w.compares.Wait() }
