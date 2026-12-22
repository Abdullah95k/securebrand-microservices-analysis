package speech

import (
	"context"
	"slices"
)

// loudGap: with nothing behind it, speech falls further than this in its
// pauses, in dB.
const loudGap = 20

// LoudBackground reports whether something goes on behind the speech and
// fills its pauses: music, a crowd, traffic. It can't tell which. Measured
// on 22 December 2026 on public Iraqi recordings, with their own music and
// noise mixed under the speech: it finds 7 in 10 when they are 10 dB under
// the voice and 8 in 10 at 5 dB, and is wrong about 1 in 20 without them.
func LoudBackground(ctx context.Context, ffmpeg string, audio []byte) (bool, error) {
	pcm, err := decode(ctx, ffmpeg, audio)
	if err != nil {
		return false, err
	}
	l := levels(pcm)
	if len(l) == 0 {
		return false, nil
	}
	slices.Sort(l)
	return l[len(l)*95/100]-l[len(l)/10] < loudGap, nil
}
