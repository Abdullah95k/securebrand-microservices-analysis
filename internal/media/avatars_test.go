package media_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestWorkerAvatarFirst (the owner, 26 Dec 2026: regular commenters first):
// with the day's cap nearly used, somebody who wrote one comment waits up to
// a day, without losing a try, and near the deadline is left out, counted
// apart; somebody with enough comments, or on enough pages, and an account
// with no comment here take the slots left; once none is, they wait for the
// next day like before, and only an account a client follows is still
// checked. With room, everybody is.
func TestWorkerAvatarFirst(t *testing.T) {
	const dailyCap = 1_000_000
	r := avatarRun(t, func(c *config.Analysis) {
		c.Faces.AvatarDailyCap = dailyCap
		c.Faces.AvatarFirst = config.AvatarFirst{Enabled: true, Apply: true, Comments: 3, Pages: 2}
	})
	r.comments("once", "p1")
	r.comments("often", "p1", "p1", "p1")
	r.comments("pages", "p1", "p2")
	r.comments("late", "p1", "p1", "p1")
	r.follow("followed")
	left := counted("left_out")

	r.used(dailyCap - 3)
	r.run("once")
	if s, tries, _ := jobState(t, r.st, "once"); s != "pending" || tries != 0 || r.checked() != 0 {
		t.Fatalf("one comment, the cap nearly used: %s, %d tries, %d checked, want pending, 0, 0", s, tries, r.checked())
	}
	if w := r.waits("once"); w < 23*time.Hour || w > 25*time.Hour {
		t.Fatalf("it waits %s, want a day", w)
	}
	for i, who := range []string{"often", "pages", "new"} {
		r.run(who)
		if s, _, _ := jobState(t, r.st, who); s != "skipped" || r.checked() != i+1 {
			t.Fatalf("%s: %s, %d checked, want skipped (acknowledged), %d", who, s, r.checked(), i+1)
		}
	}
	r.run("late")
	if s, _, later := jobState(t, r.st, "late"); s != "pending" || !later || r.checked() != 3 {
		t.Fatalf("often, the cap used: %s, later %v, %d checked, want pending, true, 3", s, later, r.checked())
	}
	r.run("followed")
	if s, _, _ := jobState(t, r.st, "followed"); s != "skipped" || r.checked() != 4 {
		t.Fatalf("followed, the cap used: %s, %d checked, want skipped, 4", s, r.checked())
	}

	// Looked at again no later than its last moment, and then left out.
	r.due("once", 16*time.Hour)
	if w := r.waits("once"); w < 9*time.Hour || w > 11*time.Hour {
		t.Fatalf("16 hours before the deadline it waits %s, want until 6 hours before it", w)
	}
	r.due("once", 5*time.Hour)
	if s, _, _ := jobState(t, r.st, "once"); s != "skipped" || r.checked() != 4 || counted("left_out") != left+1 {
		t.Fatalf("near its deadline: %s, %d checked, %v left out, want skipped, 4, 1", s, r.checked(), counted("left_out")-left)
	}

	// With room, one comment is enough.
	if time.Since(r.st.DayStart(time.Now())) > time.Minute {
		r.used(0)
		r.comments("room", "p1")
		r.run("room")
		if s, _, _ := jobState(t, r.st, "room"); s != "skipped" || r.checked() != 5 {
			t.Fatalf("one comment, with room: %s, %d checked, want skipped, 5", s, r.checked())
		}
	}
}

// TestWorkerAvatarFirstCounts: enabled without apply only counts who the
// commenters are, once per picture; whose is checked stays as it was.
func TestWorkerAvatarFirstCounts(t *testing.T) {
	r := avatarRun(t, func(c *config.Analysis) {
		c.Faces.AvatarDailyCap = 3
		c.Faces.AvatarFirst = config.AvatarFirst{Enabled: true, Comments: 3, Pages: 2}
	})
	people := func(group, comments, pages string) float64 {
		return testutil.ToFloat64(ametrics.FaceAvatarPeople.WithLabelValues(group, comments, pages))
	}
	other, often, unknown := people("other", "1", "1"), people("often", "5-9", "1"), people("unknown", "0", "0")
	face := testutil.ToFloat64(ametrics.FaceAvatarFaces.WithLabelValues("kept"))
	r.comments("once", "p1")
	r.comments("often", "p1", "p1", "p1", "p1", "p1")
	r.used(1)
	r.run("once")
	r.run("often")
	r.run("new")
	if s, _, later := jobState(t, r.st, "new"); s != "pending" || !later || r.checked() != 2 {
		t.Fatalf("the third, over the cap: %s, later %v, %d checked, want pending, true, 2", s, later, r.checked())
	}
	if people("other", "1", "1") != other+1 || people("often", "5-9", "1") != often+1 || people("unknown", "0", "0") != unknown {
		t.Fatal("want one of the others and one who writes often counted, and nobody who still waits")
	}
	if n := testutil.ToFloat64(ametrics.FaceAvatarFaces.WithLabelValues("kept")); n != face+2 {
		t.Fatalf("%v pictures with a face, want 2", n-face)
	}
	r.due("new", 5*time.Hour)
	if people("unknown", "0", "0") != unknown+1 {
		t.Fatal("dropped near its deadline, want it counted")
	}
}

// avatars runs commenters' pictures through a worker: the picture of person
// x is media x, of tt:account:x.
type avatars struct {
	*testing.T
	st   *store.Store
	w    *media.Worker
	f    *finder
	objs objects
	n    int
}

func avatarRun(t *testing.T, edit func(*config.Analysis)) *avatars {
	t.Helper()
	st, w, f, _, objs, _ := facesSetup(t, 1, edit)
	if err := st.EnsureMonths(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	return &avatars{T: t, st: st, w: w, f: f, objs: objs}
}

func (r *avatars) exec(q string, args ...any) {
	r.Helper()
	if _, err := r.st.DB.Exec(context.Background(), q, args...); err != nil {
		r.Fatal(err)
	}
}

// comments stores one comment of who's on each of pages, unread.
func (r *avatars) comments(who string, pages ...string) {
	r.Helper()
	for _, p := range pages {
		r.n++
		r.exec(`INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, observed_at, item)
			VALUES ($1, now(), 'tiktok', 'tt:post:1', $2, convert_to($3, 'UTF8'), now(), '{}')`, fmt.Sprintf("tt:comment:%d", r.n), "tt:account:"+p, "tt:account:"+who)
	}
}

func (r *avatars) follow(who string) {
	r.Helper()
	r.exec(`INSERT INTO analysis.portal_clients (client_id) VALUES ('org')`)
	r.exec(`INSERT INTO analysis.portal_sources (client_id, account_id, role) VALUES ('org', $1, 'watched')`, "tt:account:"+who)
}

// used sets how many pictures were checked today.
func (r *avatars) used(n int) {
	r.Helper()
	r.exec(`INSERT INTO analysis.face_avatar_days (day, checked) VALUES ($1::date, $2) ON CONFLICT (day) DO UPDATE SET checked = EXCLUDED.checked`,
		r.st.DayStart(time.Now()).Format(time.DateOnly), n)
}

// run announces who's picture and has it looked at.
func (r *avatars) run(who string) {
	r.Helper()
	r.objs["b/"+who] = pngBytes(r.T, 100+len(r.objs), 100)
	j := contractJob(who, "profile_picture", "", 72*time.Hour)
	j.OwnerContentID, j.SourceID = "tt:account:"+who, "tt:account:"+who
	if _, err := r.st.InsertMediaJobs(context.Background(), []*core.MediaJob{j}, "analysis"); err != nil {
		r.Fatal(err)
	}
	r.once()
}

// due has who's picture looked at again, left before its deadline.
func (r *avatars) due(who string, left time.Duration) {
	r.Helper()
	r.exec(`UPDATE analysis.media_jobs SET not_before = now(), delete_after = now() + make_interval(secs => $2) WHERE media_id = $1`, who, left.Seconds())
	r.once()
}

func (r *avatars) once() {
	r.Helper()
	if _, err := r.w.Once(context.Background()); err != nil {
		r.Fatal(err)
	}
}

// waits is how long until who's picture is looked at again.
func (r *avatars) waits(who string) time.Duration {
	r.Helper()
	var at time.Time
	if err := r.st.DB.QueryRow(context.Background(), `SELECT not_before FROM analysis.media_jobs WHERE media_id = $1`, who).Scan(&at); err != nil {
		r.Fatal(err)
	}
	return time.Until(at)
}

// checked is how many pictures were sent to the face server.
func (r *avatars) checked() int { return r.f.count() }

// counted is face_avatars_total for an outcome.
func counted(outcome string) float64 {
	return testutil.ToFloat64(ametrics.FaceAvatars.WithLabelValues(outcome))
}
