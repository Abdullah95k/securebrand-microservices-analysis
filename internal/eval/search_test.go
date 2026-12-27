package eval

import (
	"slices"
	"testing"
)

func TestShort(t *testing.T) {
	if got := Short([]float32{0.1, -0.2, 0.05, 0.9}, 3); !slices.Equal(got, []int8{64, -127, 32}) {
		t.Errorf("cut to 3, by the largest of the 3: %v", got)
	}
	if got := Short([]float32{0, 0}, 1024); !slices.Equal(got, []int8{0, 0}) {
		t.Errorf("no direction: %v", got)
	}
}

func TestPlaces(t *testing.T) {
	texts := [][]int8{{127, 0}, {0, 127}, {90, 90}, {0, 0}}
	// Near the first, but the third is asked for; the second exactly; the
	// first with another length; and one that ties with a text beside it,
	// which counts against it.
	got := Places([][]int8{{127, 30}, {0, 50}, {10, 0}, {127, 0}}, append(texts, []int8{64, 0}), []int{2, 1, 2, 0})
	if want := []int{3, 1, 3, 2}; !slices.Equal(got, want) {
		t.Errorf("places %v, want %v", got, want)
	}
	if first, ten := Within(got, 1), Within(got, 10); first != 25 || ten != 100 {
		t.Errorf("first %v, in the first ten %v", first, ten)
	}
}

func TestFirstMore(t *testing.T) {
	// 400 questions: b alone puts 40 first, a alone 20, both 100.
	a, b := make([]int, 400), make([]int, 400)
	for i := range a {
		a[i], b[i] = 2, 2
		if i < 120 {
			a[i] = 1
		}
		if i >= 20 && i < 160 {
			b[i] = 1
		}
	}
	points, ci := FirstMore(a, b)
	if points != 5 || ci[0] < 0.5 || ci[0] > 2.5 || ci[1] < 7.5 || ci[1] > 9.5 {
		t.Errorf("%v points more, 95%% %v", points, ci)
	}
	if points, ci := FirstMore(a, a); points != 0 || ci != [2]float64{} {
		t.Errorf("against itself: %v %v", points, ci)
	}
}
