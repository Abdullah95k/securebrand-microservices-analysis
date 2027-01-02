package pipeline

import "github.com/abdullah95k/securebrand-microservices-analysis/internal/core"

// WholePost is the reading of a post's text with what a later one says of the
// post as a whole, its pictures and videos included, in place of its own: mood,
// confidence, topics, intent, emotion, signals and advertising. Names and the
// mood toward them, language, code switching, keywords and toxicity stay the
// text's: the later one wasn't asked for them (prompt.WholeFields).
func WholePost(text, whole core.Result) core.Result {
	r := text
	r.Sentiment, r.Score, r.Confidence, r.CalibratedConfidence = whole.Sentiment, whole.Score, whole.Confidence, whole.CalibratedConfidence
	r.Topics, r.Intent, r.Emotion = whole.Topics, whole.Intent, whole.Emotion
	r.Sarcasm, r.Spam, r.Hate, r.Threat, r.Harassment, r.Urgent = whole.Sarcasm, whole.Spam, whole.Hate, whole.Threat, whole.Harassment, whole.Urgent
	r.AdType, r.Legal = whole.AdType, whole.Legal
	return r
}

// AgainstNames says whether a reading contradicts itself: its mood is the
// opposite of the mood toward every name it gives (all), or toward one at least
// while no name has the reading's own (some).
func AgainstNames(r *core.Result) (all, some bool) {
	against, with := 0, false
	for _, e := range r.Entities {
		if opposite(r.Sentiment, e.Sentiment) {
			against++
		}
		with = with || e.Sentiment == r.Sentiment
	}
	return against > 0 && against == len(r.Entities), against > 0 && !with
}
