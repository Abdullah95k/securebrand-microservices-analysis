package adapter

import (
	"errors"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

// LocationProfile maps an account's record (content.account.v1) to what the
// location parser reads (owner D-101).
func LocationProfile(m *contentv1.Account) location.Profile {
	p := location.Profile{
		DisplayName:       m.GetDisplayName(),
		Handle:            m.GetHandle(),
		Bio:               m.GetBio().GetText(),
		Phones:            m.GetContact().GetPhones(),
		Addresses:         m.GetContact().GetAddresses(),
		StatedCountry:     m.GetStatedCountry(),
		StatedCountryCode: m.GetStatedCountryCode(),
	}
	for _, k := range m.GetLinks() {
		p.Links = append(p.Links, location.Link{URL: k.GetUrl(), Domain: k.GetDomain(), TargetPlatform: k.GetTargetPlatform()})
	}
	if l := m.GetLocation(); l != nil {
		p.Location = location.Place{Name: l.GetName(), CountryCode: l.GetCountryCode(), City: l.GetCity(), Address: l.GetAddress()}
	}
	return p
}

// DecodeLocationRecord reads an account's record into its stated location
// observations. The record's text is not kept.
func DecodeLocationRecord(value []byte, l *location.Lists) (*core.LocationRecord, error) {
	var m contentv1.Account
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, err
	}
	if m.GetEnvelope().GetId() == "" {
		return nil, errors.New("account without envelope.id")
	}
	return LocationRecord(&m, l), nil
}

// LocationRecord is what an account's record states about where it is.
func LocationRecord(m *contentv1.Account, l *location.Lists) *core.LocationRecord {
	env := m.GetEnvelope()
	return &core.LocationRecord{AccountID: env.GetId(), Version: env.GetVersion(), Partial: env.GetPartial(),
		Observations: l.Stated(LocationProfile(m))}
}
