package store

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

var faceMatches = map[string]analysisv1.FaceMatch{
	FaceLinked:   analysisv1.FaceMatch_FACE_MATCH_LINKED,
	FacePossible: analysisv1.FaceMatch_FACE_MATCH_POSSIBLE,
	FaceUnknown:  analysisv1.FaceMatch_FACE_MATCH_UNKNOWN,
}

// contractMediaType and contractMediaRole read a contract media job's kind
// and role ("image", "content"...) back as the contract's enums.
func contractMediaType(kind string) contentv1.MediaType {
	if v, ok := contentv1.MediaType_value["MEDIA_TYPE_"+strings.ToUpper(kind)]; ok && v != 0 {
		return contentv1.MediaType(v)
	}
	return mediaType(kind)
}

func contractMediaRole(role string) contentv1.MediaRole {
	return contentv1.MediaRole(contentv1.MediaRole_value["MEDIA_ROLE_"+strings.ToUpper(role)])
}

// frac is a box edge as a fraction of the image's side, within 0 to 1.
func frac(v float32, side int) float32 {
	if side <= 0 {
		return 0
	}
	return min(max(v/float32(side), 0), 1)
}

// mediaRecords builds analysis.media_faces.v1's records: one per media item
// announced through the contract whose file's faces were looked for. A
// media item gone (its job or its link to its file: an erased account's
// pictures), unreadable or not from the contract has none (a tombstone, if
// one was sent).
//   - faces: the file's faces but those marked "not a face" (counted in
//     skipped.not_face); a video's best face per person, with its frame
//     among the frames checked;
//   - person_id, with its link's entity and review, only for a face linked
//     apart from its group (a reader takes the group's person otherwise);
//   - held: a face the matcher hasn't reached yet (no group); the record
//     goes once it has.
func mediaRecords(ctx context.Context, tx pgx.Tx, ids []string) (map[string]proto.Message, map[string]bool, error) {
	type file struct {
		width, height int
		msgs          []*analysisv1.MediaFaces
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (j.media_id) j.media_id, coalesce(j.owner_content_id, ''), coalesce(j.source_id, ''),
			j.kind, coalesce(j.role, ''), ff.sha256, ff.detector, ff.embedder, ff.width, ff.height, ff.frames, ff.found,
			ff.small, ff.turned, ff.over_limit, ff.blurred, ff.duplicate
		FROM analysis.media_jobs j
		JOIN analysis.face_media m ON m.media_id = j.media_id
		JOIN analysis.face_files ff ON ff.sha256 = m.sha256
		WHERE j.media_id = ANY($1) AND j.ack_format = $2 AND ff.status = $3
		ORDER BY j.media_id, m.linked_at DESC`, ids, core.AckContract, FacesChecked)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]proto.Message{}
	held := map[string]bool{}
	files := map[string]*file{}
	var shas []string
	for rows.Next() {
		var id, owner, account, kind, role, sha, detector, embedder string
		var width, height, frames, found, small, turned, over, blurred, dup int64
		if err := rows.Scan(&id, &owner, &account, &kind, &role, &sha, &detector, &embedder, &width, &height, &frames, &found,
			&small, &turned, &over, &blurred, &dup); err != nil {
			rows.Close()
			return nil, nil, err
		}
		// #nosec G115 -- counts
		m := &analysisv1.MediaFaces{MediaId: id, OwnerId: owner, OwnerKind: ownerKind(owner), Platform: core.PlatformCode(id),
			AccountId: account, Type: contractMediaType(kind), Role: contractMediaRole(role),
			Frames: uint32(max(frames, 1)), FacesFound: uint32(found), Detector: detector, Embedder: embedder,
			Skipped: &analysisv1.FaceSkips{Small: uint32(small), Turned: uint32(turned), OverLimit: uint32(over),
				Blurred: uint32(blurred), Duplicate: uint32(dup)}}
		out[id] = m
		f := files[sha]
		if f == nil {
			f = &file{width: int(width), height: int(height)}
			files[sha] = f
			shas = append(shas, sha)
		}
		f.msgs = append(f.msgs, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(shas) == 0 {
		return out, held, nil
	}
	rows, err = tx.Query(ctx, `SELECT f.sha256, f.face_id, f.frame, f.frame_ms, f.box, f.score, f.quality, f.group_id, f.person_id,
			g.person_id, f.match, f.match_score, f.crop_key, f.link_entity, f.link_rejected
		FROM analysis.faces f LEFT JOIN analysis.face_groups g ON g.group_id = f.group_id
		WHERE f.sha256 = ANY($1) ORDER BY f.sha256, f.frame, f.idx`, shas)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sha, crop string
		var faceID int64
		var frame int
		var frameMS, group, person, groupPerson *int64
		var box []float32
		var score, quality float32
		var match *string
		var matchScore *float32
		var entity *string
		var rejected bool
		if err := rows.Scan(&sha, &faceID, &frame, &frameMS, &box, &score, &quality, &group, &person, &groupPerson,
			&match, &matchScore, &crop, &entity, &rejected); err != nil {
			return nil, nil, err
		}
		f := files[sha]
		for _, m := range f.msgs {
			switch {
			case match != nil && *match == FaceNotFace:
				m.Skipped.NotFace++
				continue
			case match == nil || group == nil:
				held[m.GetMediaId()] = true
				continue
			}
			x := &analysisv1.Face{FaceId: idStr("face:", &faceID), Frame: uint32(max(frame, 0)), // #nosec G115 -- an index
				DetectionScore: min(max(score, 0), 1), Quality: min(max(quality, 0), 1),
				GroupId: idStr("fg:", group), Match: faceMatches[*match], CropKey: crop}
			if frameMS != nil {
				x.FrameMs = uint32(max(*frameMS, 0)) // #nosec G115 -- a video's milliseconds
			}
			if matchScore != nil {
				x.MatchScore = min(max(*matchScore, 0), 1)
			}
			if len(box) == 4 {
				x.Left, x.Top = frac(box[0], f.width), frac(box[1], f.height)
				x.Width = max(min(frac(box[2], f.width), 1-x.Left), 1e-6)
				x.Height = max(min(frac(box[3], f.height), 1-x.Top), 1e-6)
			}
			if person != nil && (groupPerson == nil || *groupPerson != *person) {
				x.PersonId = idStr("person:", person)
				x.LinkEntityId, x.LinkReview = linkReview(person, entity, rejected)
			}
			m.Faces = append(m.Faces, x)
		}
	}
	return out, held, rows.Err()
}
