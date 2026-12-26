package media

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/speech"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Which videos a second speech model hears too (analysis.media.video.compare;
// the master, 22 December 2026).
const (
	// speechPerAccount: at most this many videos of an account.
	speechPerAccount = 2
	// speechLongest: a person listens to every one of them.
	speechLongest = 3 * time.Minute
	// SpeechWaiting: with more of the new posts' videos waiting than this,
	// today's speech model has fallen behind, and the comparison waits.
	SpeechWaiting = 5
)

// SpeechWanted is how many of the videos must be long, and how many must
// have a loud background: 8 of 30.
func SpeechWanted(videos int) int { return videos * 8 / 30 }

// heard is a video's sound and what today's speech model wrote of it.
type heard struct {
	sound []byte
	text  string
	model string
	took  time.Duration
}

// compareSpeech has a second speech model hear a video whose result is
// stored, in the background. Nothing it does changes the result, and the
// workers never wait for it: while the second model hears a video, others
// are left out.
func (w *Worker) compareSpeech(ctx context.Context, j core.MediaJob, h heard) {
	if !w.Cfg.Video.Compare.Enabled || h.text == "" {
		return
	}
	if !w.comparingSpeech.TryLock() {
		ametrics.SpeechComparisons.WithLabelValues("busy").Inc()
		return
	}
	w.compares.Add(1)
	go func() {
		defer w.compares.Done()
		defer w.comparingSpeech.Unlock()
		outcome, err := w.secondHearing(ctx, j, h)
		if err != nil && ctx.Err() == nil {
			slog.Warn("analysis: video not heard by the second speech model", "outcome", outcome, "err", err)
		}
		ametrics.SpeechComparisons.WithLabelValues(outcome).Inc()
	}()
}

// secondHearing decides whether the video is one of those compared, asks
// the second model and keeps both texts.
func (w *Worker) secondHearing(ctx context.Context, j core.MediaJob, h heard) (outcome string, err error) {
	c, model := w.Cfg.Video.Compare, w.P.Cfg.Providers[w.Cfg.Video.Compare.Provider].TranscribeModel
	length := time.Duration(AudioMinutes(h.sound) * float64(time.Minute))
	if length > speechLongest || j.SourceID == "" || core.PostLink(j.OwnerContentID) == "" {
		return "not_suitable", nil
	}
	stt, ok := w.P.Providers.Transcriber(c.Provider)
	if !ok {
		return "error", errors.New("the provider has no speech-to-text")
	}
	// A little longer than the call may take, so that no other begins.
	ok, err = w.P.Store.ClaimSpeechCompare(ctx, model, c.Videos, c.StopAfter, c.Timeout+time.Minute)
	if err != nil {
		return "error", err
	} else if !ok {
		return "busy", nil
	}
	defer func() {
		if rerr := w.P.Store.ReleaseSpeechCompare(context.WithoutCancel(ctx), model); rerr != nil && err == nil {
			outcome, err = "error", rerr
		}
	}()
	st, err := w.P.Store.SpeechCompareState(ctx, model, j.SourceID)
	if err != nil {
		return "error", err
	}
	waiting, err := w.P.Store.WaitingVideos(ctx, w.Cfg.Video.STTRetryAfter)
	if err != nil {
		return "error", err
	}
	left := c.Videos - st.Done
	switch {
	case left <= 0 || st.Failed >= c.Videos || time.Since(st.StartedAt) >= c.StopAfter:
		return "over", nil
	case waiting > SpeechWaiting:
		return "behind", nil
	case st.OfAccount >= speechPerAccount:
		return "account_full", nil
	}
	loud, err := speech.LoudBackground(ctx, w.Cfg.Video.FFmpeg, h.sound)
	if err != nil {
		return "error", err
	}
	// The last places are kept for the kinds still missing.
	long, loudMissing := SpeechWanted(c.Videos)-st.Long, SpeechWanted(c.Videos)-st.Loud
	if length > store.SpeechLong {
		long--
	}
	if loud {
		loudMissing--
	}
	if max(long, 0)+max(loudMissing, 0) > left-1 {
		return "kind_full", nil
	}
	m := store.SpeechComparison{MediaID: j.MediaID, Model: model, Outcome: store.SpeechOK, SecondFirst: rand.IntN(2) == 0, // #nosec G404 -- which text is called A
		Seconds: length.Seconds(), LoudBackground: loud, ReferenceModel: h.model, Reference: h.text, ReferenceMS: h.took.Milliseconds()}
	tctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	start := time.Now()
	var text string
	if c.SplitSeconds > 0 {
		var n core.TranscriptPieces
		text, n, err = speech.Transcribe(tctx, stt, w.Cfg.Video.FFmpeg, h.sound, w.Cfg.Video.STTLanguage, c.SplitSeconds)
		m.Pieces = &n
	} else {
		text, err = stt.Transcribe(tctx, h.sound, "audio.mp3", w.Cfg.Video.STTLanguage)
	}
	m.LatencyMS = time.Since(start).Milliseconds()
	switch {
	case ctx.Err() != nil:
		return "stopped", nil
	case errors.Is(tctx.Err(), context.DeadlineExceeded) && err != nil:
		m.Outcome = store.SpeechTimeout
	case errors.Is(err, provider.ErrUnavailable):
		// Down, or not ready yet: that says nothing about the model.
		return "unreachable", err
	case err != nil:
		m.Outcome = store.SpeechFailed
	default:
		// As a transcript is kept from today's model.
		text, _ = textnorm.CutLoops(text, w.Cfg.Video.STTMaxRepeats)
		m.Text = textnorm.Truncate(text, 20000)
	}
	asked := err
	saved, err := w.P.Store.SaveSpeechComparison(ctx, m)
	if err != nil {
		return "error", err
	}
	if !saved {
		return "not_kept", nil
	}
	return m.Outcome, asked
}
