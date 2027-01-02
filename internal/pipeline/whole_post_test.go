package pipeline

import (
	"reflect"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestWholePost: the later reading gives what it was asked for, also where it
// says there is nothing, and everything else stays the text's. A new field of a
// reading has to be put on one of the two sides here.
func TestWholePost(t *testing.T) {
	kept := map[string]bool{}
	for _, f := range []string{"Lang", "Dialect", "Script", "CodeSwitch", "Entities", "NotAbout", "Keywords", "NewTopics", "Toxicity", "PrivatePersonMentions", "Refused"} {
		kept[f] = true
	}
	taken := map[string]bool{}
	for _, f := range []string{"Sentiment", "Score", "Confidence", "CalibratedConfidence", "Topics", "Intent", "Emotion", "Sarcasm", "Spam", "Hate", "Threat",
		"Harassment", "Urgent", "AdType", "Legal"} {
		taken[f] = true
	}
	full := func(s string, n int64, x float64, b bool) (r core.Result) {
		v := reflect.ValueOf(&r).Elem()
		for i := range v.NumField() {
			switch f := v.Field(i); f.Kind() {
			case reflect.String:
				f.SetString(s)
			case reflect.Int, reflect.Int64:
				f.SetInt(n)
			case reflect.Float64, reflect.Float32:
				f.SetFloat(x)
			case reflect.Bool:
				f.SetBool(b)
			case reflect.Slice:
				f.Set(reflect.MakeSlice(f.Type(), int(n), int(n)))
			}
		}
		return r
	}
	text, whole := full("text", 1, 0.1, true), full("whole", 2, 0.2, false)
	got := reflect.ValueOf(WholePost(text, whole))
	for i := range got.NumField() {
		name := got.Type().Field(i).Name
		from := reflect.ValueOf(whole).Field(i)
		if kept[name] {
			from = reflect.ValueOf(text).Field(i)
		}
		if kept[name] == taken[name] {
			t.Errorf("%s: whose is it?", name)
		} else if !reflect.DeepEqual(got.Field(i).Interface(), from.Interface()) {
			t.Errorf("%s is %v", name, got.Field(i))
		}
	}
}

func TestAgainstNames(t *testing.T) {
	for _, c := range []struct {
		mood      string
		names     []string
		all, some bool
	}{
		{"negative", nil, false, false},
		{"negative", []string{"positive"}, true, true},
		{"positive", []string{"negative", "negative"}, true, true},
		{"negative", []string{"positive", "neutral"}, false, true},
		{"negative", []string{"positive", "negative"}, false, false},
		{"neutral", []string{"positive", "negative"}, false, false},
		{"mixed", []string{"positive", "negative"}, false, false},
	} {
		r := core.Result{Sentiment: c.mood}
		for _, s := range c.names {
			r.Entities = append(r.Entities, core.Entity{Sentiment: s})
		}
		if all, some := AgainstNames(&r); all != c.all || some != c.some {
			t.Errorf("%s beside %v: %v, %v", c.mood, c.names, all, some)
		}
	}
}
