package vectors

import (
	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Event is a vector as the contract has it (analysis.text_vectors.v1), and the
// record's key.
func (v Vector) Event() (key string, m *analysisv1.TextVector) {
	values := make([]byte, len(v.Values))
	for i, x := range v.Values {
		values[i] = byte(x)
	}
	m = &analysisv1.TextVector{TextHash: []byte(v.Hash), Piece: uint32(v.Piece), Pieces: uint32(v.Pieces), CharStart: uint32(v.Start), CharEnd: uint32(v.End),
		Model: v.Model, Dims: uint32(len(v.Values)), Vector: values, MadeAt: timestamppb.New(v.MadeAt)}
	return contracts.TextVectorKey(m.TextHash, m.Piece, m.Dims, m.Model), m
}
