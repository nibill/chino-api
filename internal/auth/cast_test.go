package auth

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// A cast session's upstream pass is the same value for every request of the
// session, another for another session, signed as a stream pass with the
// sender's rights at its end, and opens nothing on chino-api's own routes:
// VerifyPass refuses it, whatever rights it carries.
func TestAnUpstreamPassOpensNothingHere(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	twelve, height := 12, 1080
	rights := Rights{Libraries: []string{"films"}, MaxRating: &twelve, MaxHeight: &height}
	exp := time.Now().Add(6 * time.Hour)
	one, err := s.MintCast("sender-1", 7, film, rights, exp)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := s.MintCast("sender-1", 7, film, rights, exp)
	other, _ := s.MintCast("sender-1", 8, film, rights, exp)
	if one != again || one == other {
		t.Errorf("one session's passes %q %q, another's %q: want the same for one, another for the other", one, again, other)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(one[:strings.IndexByte(one, '.')])
	if want := "sender-1;cast=7;item=" + film + ";libraries=films;max_height=1080;max_rating=12|"; !strings.HasPrefix(string(payload), want) {
		t.Errorf("user part %q, want it to start %q", payload, want)
	}
	// What chino-stream checks: the signature and the expiry.
	if user, err := s.verify(one); err != nil || !strings.HasPrefix(user, "sender-1;cast=7;") {
		t.Errorf("the signature of an upstream pass: %q %v", user, err)
	}
	for _, pass := range []string{one, other} {
		if user, _, err := s.VerifyPass(pass); err == nil {
			t.Errorf("VerifyPass took an upstream pass, as %q", user)
		}
	}
	plain, _, _ := s.MintPass("sender-1", rights, time.Hour)
	if user, _, err := s.VerifyPass(plain); err != nil || user != "sender-1" {
		t.Errorf("a stream pass: %q %v", user, err)
	}
	if _, err := s.MintCast("a;b", 1, film, rights, exp); err != ErrPassSubject {
		t.Errorf("a subject with a ;: %v, want ErrPassSubject", err)
	}
}

const film = "0f000000-0000-4000-8000-000000000001"

// An upstream pass is for a title of the catalog's shape alone, a lower-case
// UUID: for any other id, one a sender could have chosen, nothing is signed.
func TestAnUpstreamPassIsForATitleOfTheCatalogsShape(t *testing.T) {
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	twelve := 12
	exp := time.Now().Add(time.Hour)
	for _, id := range []string{
		"", "film", strings.ToUpper(film), "0F000000-0000-4000-8000-000000000001", "%30f000000-0000-4000-8000-000000000001",
		film + ";max_rating=99", film[:35] + ";", film[:35] + "|", film + "|1", film + "0", film[:35], " " + film, film + "\n",
		"0f000000_0000_4000_8000_000000000001", "0f0000000000400080000000000000010000", "0g000000-0000-4000-8000-000000000001",
		film + ";item=" + film,
	} {
		if pass, err := s.MintCast("sender-1", 1, id, Rights{MaxRating: &twelve}, exp); err != ErrCastItem || pass != "" {
			t.Errorf("the id %q: %q %v, want ErrCastItem and no pass", id, pass, err)
		}
	}
	if _, err := s.MintCast("sender-1", 1, film, Rights{MaxRating: &twelve}, exp); err != nil {
		t.Errorf("the catalog's id: %v", err)
	}
	if !CastItemID(film) || CastItemID(strings.ToUpper(film)) {
		t.Errorf("CastItemID: the catalog's id in lower case alone")
	}
}

// The marks a cast session keeps read back as the rights they were made of,
// as a pass's: no downloads, one stream.
func TestTheMarksOfACastSessionAreTheSendersRights(t *testing.T) {
	twelve, height := 12, 720
	for _, r := range []Rights{
		{},
		{MaxRating: &twelve},
		{Libraries: []string{"films", "shows"}, MaxHeight: &height, MaxRating: &twelve},
		{Libraries: []string{}},
	} {
		got := RightsOfMarks(PassMarks(r))
		if PassMarks(got) != PassMarks(r) || !got.FromPass || !got.NoDownloads || got.MaxStreams == nil || *got.MaxStreams != 1 {
			t.Errorf("%q read back as %+v", PassMarks(r), got)
		}
	}
}
