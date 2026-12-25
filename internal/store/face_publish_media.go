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

// mediaFaces is a media item's record being built.
type mediaFaces struct {
	job           core.MediaJob // its IDs as stored
	sha           string
	width, height int
	contract      bool          // announced through the contract
	checked       bool          // its file was read
	was           string        // face_media.fb_result before
	pub           core.MediaJob // its IDs as published
	outcome       string        // FBSent, or why it isn't published
	msg           *analysisv1.MediaFaces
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
//
// With fbs (analysis.media.facebook_results.publish), the files fbs
// announced itself too, under the contract's IDs: posts', comments' and
// followed accounts' own, not a commenter's own picture. What became of each
// is kept in face_media.fb_result; one sent before goes on being sent.
func mediaRecords(ctx context.Context, tx pgx.Tx, ids []string, fbs bool) (map[string]proto.Message, map[string]bool, error) {
	type file struct {
		width, height int
		msgs          []*mediaFaces
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (j.media_id) j.media_id, coalesce(j.owner_content_id, ''), coalesce(j.source_id, ''),
			j.kind, coalesce(j.role, ''), ff.sha256, ff.detector, ff.embedder, ff.width, ff.height, ff.frames, ff.found,
			ff.small, ff.turned, ff.over_limit, ff.blurred, ff.duplicate, ff.status, j.ack_format = $2, coalesce(m.fb_result, '')
		FROM analysis.media_jobs j
		JOIN analysis.face_media m ON m.media_id = j.media_id
		JOIN analysis.face_files ff ON ff.sha256 = m.sha256
		WHERE j.media_id = ANY($1) AND (j.ack_format = $2 OR $4 OR m.fb_result = '`+FBSent+`')
		ORDER BY j.media_id, ff.status = $3 DESC, m.linked_at DESC`, ids, core.AckContract, FacesChecked, fbs)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]proto.Message{}
	held := map[string]bool{}
	files := map[string]*file{}
	var shas []string
	var all []*mediaFaces
	for rows.Next() {
		x := &mediaFaces{}
		var kind, detector, embedder, status string
		var frames, found, small, turned, over, blurred, dup int64
		if err := rows.Scan(&x.job.MediaID, &x.job.OwnerContentID, &x.job.SourceID, &kind, &x.job.Role, &x.sha, &detector, &embedder,
			&x.width, &x.height, &frames, &found, &small, &turned, &over, &blurred, &dup, &status, &x.contract, &x.was); err != nil {
			rows.Close()
			return nil, nil, err
		}
		x.checked = status == FacesChecked
		// #nosec G115 -- counts
		x.msg = &analysisv1.MediaFaces{Type: contractMediaType(kind), Role: contractMediaRole(x.job.Role),
			Frames: uint32(max(frames, 1)), FacesFound: uint32(found), Detector: detector, Embedder: embedder,
			Skipped: &analysisv1.FaceSkips{Small: uint32(small), Turned: uint32(turned), OverLimit: uint32(over),
				Blurred: uint32(blurred), Duplicate: uint32(dup)}}
		all = append(all, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// fbs's own files under the contract's IDs, and which don't go out.
	var owners []string
	for _, x := range all {
		if x.pub, x.outcome = x.job, FBSent; x.contract {
			continue
		}
		if x.pub, x.outcome = fbIDs(x.job); x.outcome == FBSent && ownerKind(x.pub.OwnerContentID) == "account" {
			owners = append(owners, x.pub.OwnerContentID)
		}
	}
	followed, err := followedAccounts(ctx, tx, owners)
	if err != nil {
		return nil, nil, err
	}
	left := map[string][]string{} // the files left out, by why
	for _, x := range all {
		id, j := x.job.MediaID, x.pub
		if !x.contract {
			if x.outcome == FBSent && ownerKind(j.OwnerContentID) == "account" && !followed[j.OwnerContentID] {
				x.outcome = FBNotFollowed
			}
			if x.outcome == FBSent && !x.checked {
				x.outcome = fbUnreadable
			}
			if x.outcome != FBSent && x.was != FBSent {
				left[x.outcome] = append(left[x.outcome], id)
				continue
			}
		}
		if !x.checked {
			continue
		}
		x.msg.MediaId, x.msg.OwnerId, x.msg.OwnerKind = j.MediaID, j.OwnerContentID, ownerKind(j.OwnerContentID)
		x.msg.Platform, x.msg.AccountId = core.PlatformCode(j.MediaID), j.SourceID
		out[id] = x.msg
		f := files[x.sha]
		if f == nil {
			f = &file{width: x.width, height: x.height}
			files[x.sha] = f
			shas = append(shas, x.sha)
		}
		f.msgs = append(f.msgs, x)
	}
	for outcome, ids := range left {
		if err := markFBFaces(ctx, tx, ids, outcome); err != nil {
			return nil, nil, err
		}
	}
	if len(shas) == 0 {
		return out, held, nil
	}
	rows, err = tx.Query(ctx, `SELECT f.sha256, f.face_id, f.frame, f.frame_ms, f.box, f.score, f.quality, f.group_id, f.person_id,
			g.person_id, f.match, f.match_score, f.crop_key, f.link_entity, f.link_rejected,
			-- How alike it is to the group's other faces on average, from
			-- the group's sum less the face itself.
			CASE WHEN g.faces > 1 AND g.vsum IS NOT NULL
				THEN round(((-(g.vsum <#> f.vector::vector) - 1) / (g.faces - 1))::numeric, 3)::real ELSE 0 END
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
		var groupScore float32
		if err := rows.Scan(&sha, &faceID, &frame, &frameMS, &box, &score, &quality, &group, &person, &groupPerson,
			&match, &matchScore, &crop, &entity, &rejected, &groupScore); err != nil {
			return nil, nil, err
		}
		f := files[sha]
		for _, item := range f.msgs {
			m := item.msg
			switch {
			case match != nil && *match == FaceNotFace:
				m.Skipped.NotFace++
				continue
			case match == nil || group == nil:
				held[item.job.MediaID] = true
				continue
			}
			x := &analysisv1.Face{FaceId: idStr("face:", &faceID), Frame: uint32(max(frame, 0)), // #nosec G115 -- an index
				DetectionScore: min(max(score, 0), 1), Quality: min(max(quality, 0), 1),
				GroupId: idStr("fg:", group), GroupScore: min(max(groupScore, 0), 1), Match: faceMatches[*match], CropKey: crop}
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
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var sent, visible []string // fbs's own going out for the first time, and their files
	for sha, f := range files {
		for _, x := range f.msgs {
			if x.contract || x.was == FBSent || held[x.job.MediaID] {
				continue
			}
			sent, visible = append(sent, x.job.MediaID), append(visible, sha)
		}
	}
	if err := markFBFaces(ctx, tx, sent, FBSent); err != nil {
		return nil, nil, err
	}
	if err := queueVisibleFaces(ctx, tx, visible); err != nil {
		return nil, nil, err
	}
	return out, held, nil
}
