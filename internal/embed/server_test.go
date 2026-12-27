package embed_test

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
)

// TestServer checks the real vector server (deploy/embed; CI's images job):
// a text in Iraqi is nearer to the same news in formal Arabic than to other
// news, every vector has length 1, and a text comes out the same alone and
// among others, but for the 8-bit rounding (0.98 alike on average).
func TestServer(t *testing.T) {
	url := os.Getenv("SB_TEST_EMBED_URL")
	if url == "" {
		t.Skip("SB_TEST_EMBED_URL not set")
	}
	c := &embed.Client{URL: url}
	iraqi := []string{"الكهرباء مقطوعة من الصبح والجو نار", "شكد صار سعر الدولار اليوم؟", "المنتخب فاز والناس طلعت للشارع تحتفل"}
	formal := []string{"انقطاع التيار الكهربائي منذ ساعات الصباح وسط ارتفاع درجات الحرارة", "سعر صرف الدولار في الأسواق المحلية لهذا اليوم", "احتفالات في الشوارع بعد فوز المنتخب الوطني"}
	long := strings.Repeat("خبر طويل عن مشروع جديد في المدينة. ", 400)
	vecs, _, err := c.Embed(context.Background(), append(append(append([]string{}, iraqi...), formal...), long))
	if err != nil {
		t.Fatal(err)
	}
	dot := func(a, b []float32) float64 {
		var s float64
		for i := range a {
			s += float64(a[i]) * float64(b[i])
		}
		return s
	}
	for i, v := range vecs {
		if n := math.Sqrt(dot(v, v)); len(v) != 1024 || math.Abs(n-1) > 0.001 {
			t.Errorf("text %d: %d values, length %f", i, len(v), n)
		}
	}
	for i := range iraqi {
		same := dot(vecs[i], vecs[3+i])
		for k := range formal {
			if other := dot(vecs[i], vecs[3+k]); k != i && other > same-0.05 {
				t.Errorf("%q is %.2f near its own news and %.2f near %q", iraqi[i], same, other, formal[k])
			}
		}
	}
	alone, _, err := c.Embed(context.Background(), iraqi[:1])
	if err != nil {
		t.Fatal(err)
	}
	if near := dot(alone[0], vecs[0]); near < 0.95 {
		t.Errorf("the same text alone and among others: %.4f alike", near)
	}
}
