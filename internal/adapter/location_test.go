package adapter

import (
	"testing"

	"google.golang.org/protobuf/proto"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

// An account's record gives what it states about where it is (D-101):
// its stated country, place, contacts, links, bio and name.
func TestDecodeLocationRecord(t *testing.T) {
	l, err := location.Default()
	if err != nil {
		t.Fatal(err)
	}
	m := &contentv1.Account{
		Envelope:          &contentv1.Envelope{Id: "fb:account:42", Platform: "fb", Kind: "account", Version: 7, Partial: true},
		DisplayName:       "مطعم الضيافة 🇮🇶",
		Bio:               &contentv1.Text{Text: "أطيب المشويات في الكرادة"},
		StatedCountryCode: "IQ",
		Contact:           &contentv1.Contact{Phones: []string{"+964 770 000 0000"}, Addresses: []string{"الكرادة داخل، بغداد"}},
		Links:             []*contentv1.Link{{Url: "https://example.iq/menu", Domain: "example.iq"}},
		Location:          &contentv1.Location{Name: "Basra", CountryCode: "IQ", City: "Basra"},
	}
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r, err := DecodeLocationRecord(b, l)
	if err != nil {
		t.Fatal(err)
	}
	if r.AccountID != "fb:account:42" || r.Version != 7 || !r.Partial {
		t.Errorf("record %+v", r)
	}
	kinds := map[analysisv1.LocationSignalKind]bool{}
	for _, o := range r.Observations {
		if o.Country != "IQ" {
			t.Errorf("observation %+v", o)
		}
		kinds[o.Kind] = true
	}
	for _, k := range []analysisv1.LocationSignalKind{
		analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_STATED_COUNTRY, analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_STATED_LOCATION,
		analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_CONTACT_ADDRESS, analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_PHONE_CODE,
		analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_WEB_DOMAIN, analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_BIO,
		analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME,
	} {
		if !kinds[k] {
			t.Errorf("no %v observation: %+v", k, r.Observations)
		}
	}
	// A handle counts as the name does.
	b, _ = proto.Marshal(&contentv1.Account{Envelope: &contentv1.Envelope{Id: "fb:account:44", Version: 1}, DisplayName: "ورد", Handle: "basra.flowers"})
	if r, err := DecodeLocationRecord(b, l); err != nil || len(r.Observations) != 1 || r.Observations[0].Subdivision != "IQ-BA" {
		t.Errorf("a handle: %+v %v", r, err)
	}
	// Nothing stated: a record with no observations.
	b, _ = proto.Marshal(&contentv1.Account{Envelope: &contentv1.Envelope{Id: "fb:account:43", Version: 1}, DisplayName: "علي"})
	if r, err := DecodeLocationRecord(b, l); err != nil || len(r.Observations) != 0 {
		t.Errorf("nothing stated: %+v %v", r, err)
	}
	b, _ = proto.Marshal(&contentv1.Account{DisplayName: "Iraq News"})
	if _, err := DecodeLocationRecord(b, l); err == nil {
		t.Error("a record without its ID read")
	}
	if _, err := DecodeLocationRecord([]byte{0xff}, l); err == nil {
		t.Error("bytes that aren't a record read")
	}
}
