package media

import (
	"context"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// An Instagram post's picture comes twice while igs takes the small one that the
// account's list shows (ig.list_first.pictures): that one with the post, and the
// large one of its page about a day later. With media.list_pictures the first
// that is read is read for both, and the faces, which the small one shows too
// small, are looked for in the large one (core.ListPicture).

// listPicture is the media IDs of the small and the large picture of the post j
// belongs to, or none when they don't matter for j.
func (w *Worker) listPicture(j core.MediaJob) (list, page string) {
	if !w.Cfg.ListPictures || j.Kind != "image" || j.Role != "content" {
		return "", ""
	}
	return core.ListPicture(j.OwnerContentID)
}

// smallCopy reports whether j is the small picture, whose large one follows.
func (w *Worker) smallCopy(j core.MediaJob) bool {
	list, _ := w.listPicture(j)
	return list != "" && j.MediaID == list
}

// samePicture is the media ID of the file that shows the same picture as j in
// another size, or "": of a post's small picture the large one, and the other
// way round. The first picture in a carousel is the same file as the carousel's
// own large one, so the small one is its too.
func (w *Worker) samePicture(ctx context.Context, j core.MediaJob) (string, error) {
	switch list, page := w.listPicture(j); {
	case list == "":
		return "", nil
	case j.MediaID == list:
		return page, nil
	case j.MediaID == page:
		return list, nil
	default:
		ok, err := w.P.Store.MediaIsFile(ctx, page, j.Sha256)
		if err != nil || !ok {
			return "", err
		}
		return list, nil
	}
}

// take marks the picture of j as being read by this process. It isn't j's turn
// while another worker reads the same file, or the same picture in another size.
// free, always to be called, takes back what it marked.
func (w *Worker) take(j core.MediaJob, same string) (free func(), mine bool) {
	var held []string
	free = func() {
		for _, k := range held {
			w.inHand.Delete(k)
		}
	}
	keys := []string{j.Sha256}
	if same != "" {
		list, _ := w.listPicture(j)
		keys = append(keys, list)
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, busy := w.inHand.LoadOrStore(k, true); busy {
			return free, false
		}
		held = append(held, k)
	}
	return free, true
}
