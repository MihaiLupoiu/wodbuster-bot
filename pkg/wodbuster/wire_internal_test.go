package wodbuster

import (
	"encoding/json"
	"errors"
	"testing"
)

// The bodies below are trimmed copies of what firespain answered on
// 2026-09-20. They exist because the first version of wireAction was deduced
// from minified JavaScript rather than observed: it looked for the verdict at
// the top level, found nothing, and turned two successful bookings into
// "rejected with no reason given". A test that pins the real shape is the
// cheapest way to keep that from coming back.
const (
	realRejection = `{"Mantenimiento":false,"Title":"Mañana, lunes 21/09","ToDay":1789948800,
		"Res":{"EsCorrecto":false,"ErrorMsg":"Ya estabas apuntado a esta clase.","NeedAdminConfirm":false},
		"Data":[]}`
	realSuccess = `{"Mantenimiento":false,"ToDay":1789948800,
		"Res":{"EsCorrecto":true,"ErrorMsg":"","NeedAdminConfirm":false},"Data":[]}`
	topLevelSuccess = `{"EsCorrecto":true,"ErrorMsg":""}`
)

func TestWireActionReadsTheVerdictUnderRes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		wantOK  bool
		wantMsg string
	}{
		{"rejection", realRejection, false, "Ya estabas apuntado a esta clase."},
		{"success", realSuccess, true, ""},
		{"top-level fallback", topLevelSuccess, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw wireAction
			if err := json.Unmarshal([]byte(tc.body), &raw); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			res := raw.result()
			if res.EsCorrecto != tc.wantOK {
				t.Errorf("EsCorrecto = %v, want %v", res.EsCorrecto, tc.wantOK)
			}
			if got := res.message(); got != tc.wantMsg {
				t.Errorf("message = %q, want %q", got, tc.wantMsg)
			}
		})
	}
}

// The wording matters: "Ya estabas apuntado" is what a second Inscribir gets,
// and the race package treats it as a booking that already landed.
func TestClassifyAlreadyBooked(t *testing.T) {
	err := classify("Book", "Ya estabas apuntado a esta clase.")
	if !errors.Is(err, ErrAlreadyBooked) {
		t.Errorf("classify(...) = %v, want ErrAlreadyBooked", err)
	}
}

func TestClassifyDoesNotConfuseCancelWithBooked(t *testing.T) {
	err := classify("Cancel", "No estabas inscrito")
	if errors.Is(err, ErrAlreadyBooked) {
		t.Errorf("classify(...) = %v, want a plain APIError", err)
	}
}

// Both messages are verbatim from firespain on 2026-09-20.
func TestClassifyRealMessages(t *testing.T) {
	for _, tc := range []struct {
		msg  string
		want error
	}{
		{"No puedes apuntarte porque ya te has apuntado a todas las clases de tu tarifa  y no tienes créditos suficientes de clases sueltas.", ErrQuotaExceeded},
		{"Ya estabas apuntado a esta clase.", ErrAlreadyBooked},
		{"La clase está completa", ErrClassFull},
	} {
		if err := classify("Book", tc.msg); !errors.Is(err, tc.want) {
			t.Errorf("classify(%q) = %v, want %v", tc.msg, err, tc.want)
		}
	}
}

// On 2026-12-20 firespain's LoadClass started carrying Valor.Id as an opaque
// token instead of a number, and the strict int64 made every day unreadable.
// The token must come through verbatim, the old numeric form must still
// decode, and a class with no id must not take the rest of the day with it.
func TestWireDayAcceptsTokenAndNumberIDs(t *testing.T) {
	const token = "r1_kj2_kMP1yQAsyE4KuL6Wh_tBOsFAoYtJD9nZOj3bpqLbZVDAzFp7GKihYkmNIzV7dQtRumfmPp1m4glL35IPND655ay-aYXp-5fDrJgceQs1"
	body := `{"Title":"x","SegundosHastaPublicacion":-5,"TipoNoClases":"","Data":[{"Hora":"07:00","Valores":[
		{"TipoEstado":"Inscribible","Valor":{"Id":"` + token + `","Nombre":"Wod","Plazas":12,"HoraComienzo":"07:00:00","AtletasEntrenando":[]}},
		{"TipoEstado":"Inscribible","Valor":{"Id":39205,"Nombre":"Hybrid","Plazas":"15","HoraComienzo":"07:00","AtletasEntrenando":[]}},
		{"TipoEstado":"Inscribible","Valor":{"Id":null,"Nombre":"Odd","Plazas":null,"HoraComienzo":"07:00"}}
	]}]}`
	var raw wireDay
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	s := raw.toSchedule(NewDate(2026, 12, 21))
	if !s.Published || len(s.Classes) != 3 {
		t.Fatalf("published=%v classes=%d, want true and 3", s.Published, len(s.Classes))
	}
	for i, want := range []struct {
		id  ClassID
		cap int
	}{{token, 12}, {"39205", 15}, {"", 0}} {
		if c := s.Classes[i]; c.ID != want.id || c.Capacity != want.cap {
			t.Errorf("class %d: id=%q cap=%d, want id=%q cap=%d", i, c.ID, c.Capacity, want.id, want.cap)
		}
	}
}

// On the waiting list WodBuster sends an empty TipoEstado and says so in
// EstadoListaEspera (firespain, Mon 21/12 07:00 Wod, 2026-12-20).
func TestWireDayReadsTheWaitingList(t *testing.T) {
	body := `{"SegundosHastaPublicacion":-5,"Data":[{"Hora":"07:00","Valores":[
		{"TipoEstado":"","Valor":{"Id":"r1_a","Nombre":"Wod","Plazas":12,"HoraComienzo":"07:00:00","EstadoListaEspera":{"EnLista":true}}},
		{"TipoEstado":"Borrable","Valor":{"Id":"r1_b","Nombre":"Hybrid","Plazas":15,"HoraComienzo":"07:00:00","EstadoListaEspera":{"EnLista":true}}},
		{"TipoEstado":"Avisable","Valor":{"Id":"r1_c","Nombre":"Open","Plazas":8,"HoraComienzo":"07:00:00","EstadoListaEspera":{"EnLista":false}}}
	]}]}`
	var raw wireDay
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	s := raw.toSchedule(NewDate(2026, 12, 21))
	for i, want := range []ClassState{StateWaitlisted, StateBooked, StateWaitlistable} {
		if got := s.Classes[i].State; got != want {
			t.Errorf("class %d: state %v, want %v", i, got, want)
		}
	}
}
