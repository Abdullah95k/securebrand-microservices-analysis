package textnorm

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCutLoops(t *testing.T) {
	rep := strings.Repeat
	for name, c := range map[string]struct{ in, want string }{
		"ordinary speech":           {"هلا بيكم، اليوم نحچي عن الخدمة. شكرا شكرا", "هلا بيكم، اليوم نحچي عن الخدمة. شكرا شكرا"},
		"four times is speech":      {"لا لا لا لا ما اقبل", "لا لا لا لا ما اقبل"},
		"one word":                  {"قال " + rep("نعم ", 24) + "وراح", "قال نعم نعم نعم نعم … وراح"},
		"a phrase to the end":       {"اهلا " + rep("اشتركوا في القناة. ", 22), "اهلا " + rep("اشتركوا في القناة. ", 4) + "…"},
		"marks and spelling differ": {"أنا انا، أنا - انا! أنا انا كنت", "أنا انا، أنا - انا! … كنت"},
		"a letter":                  {"صار " + rep("ا", 222) + " زين", "صار ااا زين"},
		"a group of letters":        {"ضحك " + rep("ها", 60), "ضحك هاهاها"},
		"laughter stays":            {"هههههههه حلو", "هههههههه حلو"},
		"a long number stays":       {"200000000000000 دينار", "200000000000000 دينار"},
		"a loop in a loop":          {rep(rep("لا ", 9)+"تعال ", 8), "لا لا لا لا … تعال لا لا لا لا … تعال لا لا لا لا … تعال لا لا لا لا … تعال …"},
		"two loops":                 {rep("نعم ", 9) + "بس " + rep("كلا ", 9), "نعم نعم نعم نعم … بس كلا كلا كلا كلا …"},
		"empty":                     {"", ""},
		"only marks":                {"- - - - - - -", "- - - - - - -"},
	} {
		got, cut := CutLoops(c.in, 4)
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if (cut > 0) != (c.in != c.want) {
			t.Errorf("%s: %d characters cut", name, cut)
		}
		if again, _ := CutLoops(got, 4); again != got {
			t.Errorf("%s: cut again: %q", name, again)
		}
		if off, n := CutLoops(c.in, 0); off != c.in || n != 0 {
			t.Errorf("%s: a limit of 0 changed the text", name)
		}
	}
}

func FuzzCutLoops(f *testing.F) {
	f.Add("لا لا لا لا لا لا - اااااااااااااااا", 4)
	f.Add("a a a a a\u00a0a\xff\xff b", 1)
	f.Fuzz(func(t *testing.T, s string, limit int) {
		got, cut := CutLoops(s, limit)
		if utf8.RuneCountInString(got) > utf8.RuneCountInString(s) || cut == 0 && limit <= 0 && got != s {
			t.Fatalf("%q -> %q, %d", s, got, cut)
		}
	})
}
