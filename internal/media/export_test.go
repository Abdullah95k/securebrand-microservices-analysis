package media

import (
	"context"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// What the tests check about QR codes mustn't depend on how fast the
// machine is.
func init() { qrLimit = 2 * time.Minute }

// WaitCompared waits for the second model's readings under way.
func (w *Worker) WaitCompared() { w.compares.Wait() }

// Claim claims the next job.
func (w *Worker) Claim(ctx context.Context) ([]core.MediaJob, error) { return w.claim(ctx) }
