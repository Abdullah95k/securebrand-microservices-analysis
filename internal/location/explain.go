package location

import (
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
)

// Sign is the rule by which an observation was read. A person's check of a
// sample counts each apart, so that a weak one can go without the others.
type Sign string

// The signs in use since December 2026.
const (
	SignCountry  Sign = "country"
	SignLocation Sign = "location"
	SignAddress  Sign = "address"
	SignBio      Sign = "bio"
	SignName     Sign = "name"
	SignFlag     Sign = "flag"
	SignPhone    Sign = "phone"
	SignDomain   Sign = "domain"
)

// The signs of 1 January 2027, which no person has checked yet.
const (
	SignHandle     Sign = "handle"
	SignNewName    Sign = "new_name"
	SignCue        Sign = "cue"
	SignTrade      Sign = "trade"
	SignPhoneLocal Sign = "phone_local"
	SignPhone964   Sign = "phone_964"
	SignLandline   Sign = "landline"
	SignKRD        Sign = "krd"
)

// Signs are all of them, the unchecked ones last, each with what it means to
// a reader.
var Signs = []struct {
	Sign  Sign
	Means string
}{
	{SignCountry, "The platform itself names the country"},
	{SignLocation, "The location shown on the account"},
	{SignAddress, "The contact address"},
	{SignBio, "A place named in the bio"},
	{SignName, "A place in the account's name"},
	{SignFlag, "A flag or a nationality word"},
	{SignPhone, "The country code of a phone number"},
	{SignDomain, "The ending of the website's address"},
	{SignHandle, "A place in the handle"},
	{SignNewName, "A town or quarter added to our list in January"},
	{SignCue, "A word like \"our address\" or \"branch\" before the place, or \"governorate\" after it"},
	{SignTrade, "A word of business beside the place, such as \"restaurant\""},
	{SignPhoneLocal, "A mobile number written the Iraqi way (07...)"},
	{SignPhone964, "A mobile number with 964 but without +"},
	{SignLandline, "The area code of a landline number"},
	{SignKRD, "A website that ends in .krd"},
}

// Unchecked: no person has looked at a sample of its places yet.
func (s Sign) Unchecked() bool {
	switch s {
	case SignHandle, SignNewName, SignCue, SignTrade, SignPhoneLocal, SignPhone964, SignLandline, SignKRD:
		return true
	}
	return false
}

// Explain says where an account is from and by which sign: the heaviest
// observation that says what was decided. When the checked signs alone would
// have decided otherwise, or nothing, it is an unchecked one. No sign when
// nothing is known.
func (l *Lists) Explain(p Profile) (Result, Sign) {
	obs := l.Stated(p)
	r := Decide(obs)
	if r.Basis != analysisv1.LocationBasis_LOCATION_BASIS_STATED {
		return r, ""
	}
	var checked []Observation
	for _, o := range obs {
		if !o.Sign.Unchecked() {
			checked = append(checked, o)
		}
	}
	before := Decide(checked)
	added := before.Country != r.Country || before.Subdivision != r.Subdivision || before.City != r.City
	var by Sign
	best := -1.0
	for _, o := range obs {
		if o.Country != r.Country {
			continue
		}
		w := weight(o)
		if o.Subdivision == r.Subdivision {
			w += 2
		}
		if o.City == r.City {
			w += 2
		}
		if o.Sign.Unchecked() == added {
			w += 10
		}
		if w > best {
			best, by = w, o.Sign
		}
	}
	return r, by
}

// Governorate is the English name of one of Iraq's governorates, by its code.
func (l *Lists) Governorate(code string) string { return l.governorates[code] }
