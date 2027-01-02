package core

import "testing"

// TestListPicture: the IDs are those igs gives (the UUIDv5 of the post's number
// and the variant, worked out apart with Python's uuid module).
func TestListPicture(t *testing.T) {
	list, page := ListPicture("ig:post:3535000000000000001")
	if list != "ig:media:acf0bd90-a60e-566a-88d1-d7170e216044" || page != "ig:media:70b37fd8-277e-5df3-b1c2-a6e01f0df92a" {
		t.Fatalf("list %s, page %s", list, page)
	}
	for _, id := range []string{"", "ig:post:", "ig:comment:3535000000000000001", "ig:account:1", "tt:post:1", "fb:post:1"} {
		if list, page := ListPicture(id); list != "" || page != "" {
			t.Errorf("%q: %q and %q, want none", id, list, page)
		}
	}
}
