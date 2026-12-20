package wodbuster

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"
)

// The shapes WodBuster actually sends. Nothing here escapes the package: the
// Spanish field names, the ticks and the state strings all stop at this file.

type wireDay struct {
	Title                    string  `json:"Title"`
	Version                  int64   `json:"Version"`
	SegundosHastaPublicacion float64 `json:"SegundosHastaPublicacion"`
	TipoNoClases             string  `json:"TipoNoClases"`
	Data                     []struct {
		Hora    string `json:"Hora"`
		Valores []struct {
			TipoEstado string `json:"TipoEstado"`
			Valor      struct {
				Id                wireInt           `json:"Id"`
				Nombre            string            `json:"Nombre"`
				Plazas            wireInt           `json:"Plazas"`
				HoraComienzo      string            `json:"HoraComienzo"`
				AtletasEntrenando []json.RawMessage `json:"AtletasEntrenando"`
			} `json:"Valor"`
		} `json:"Valores"`
	} `json:"Data"`
}

func (w wireDay) toSchedule(d Date) Schedule {
	s := Schedule{Date: d, Published: len(w.Data) > 0, NoClassesReason: w.TipoNoClases}

	// The counter is only meaningful while it is still in the future; once the
	// day is out the server keeps counting and it goes negative.
	if w.SegundosHastaPublicacion > 0 {
		s.OpensIn = time.Duration(w.SegundosHastaPublicacion * float64(time.Second))
	}

	for _, block := range w.Data {
		for _, v := range block.Valores {
			start, err := ParseTimeOfDay(v.Valor.HoraComienzo)
			if err != nil {
				// Fall back to the block's own hour; if that is unreadable too,
				// keep the class with a zero time rather than dropping it.
				start, _ = ParseTimeOfDay(block.Hora)
			}
			s.Classes = append(s.Classes, Class{
				ID:       ClassID(v.Valor.Id),
				Name:     v.Valor.Nombre,
				Date:     d,
				Start:    start,
				Capacity: int(v.Valor.Plazas),
				Booked:   len(v.Valor.AtletasEntrenando),
				State:    parseState(v.TipoEstado),
				raw:      v.TipoEstado,
			})
		}
	}
	return s
}

// wireInt is a number WodBuster sometimes sends as a JSON string.
//
// On 2026-12-20 the published LoadClass payload for firespain carried
// Valor.Id as a string ("cannot unmarshal string into Go struct field
// .Data.Valores.Valor.Id of type int64"); the week before it was a number. A
// strict int64 made the whole day unreadable, the race package swallowed that
// as a poll failure for 90 s and every goal came back "day never published".
// This accepts 39204, "39204", "" and null. A string that is not a number
// decodes as 0 rather than failing the whole day: one odd entry must not hide
// every other class. Client.action refuses id 0, so it cannot be booked blind.
type wireInt int64

func (n *wireInt) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*n = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := strconv.ParseInt(string(bytes.TrimSpace([]byte(s))), 10, 64)
		if err != nil {
			*n = 0
			return nil
		}
		*n = wireInt(v)
		return nil
	}
	var v json.Number
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	i, err := v.Int64()
	if err != nil {
		f, ferr := v.Float64()
		if ferr != nil {
			return err
		}
		i = int64(f)
	}
	*n = wireInt(i)
	return nil
}

// wireAction is the answer to Inscribir / Avisar / Borrar.
//
// The body is the whole refreshed day — the same payload LoadClass returns —
// and the verdict on what we just asked for sits in one small object under
// "Res". Reading the verdict at the top level finds nothing, which decodes as
// a rejection with no message: a booking that worked then reads as a failure.
// Observed against firespain on 2026-09-20; before that this type was a guess.
type wireAction struct {
	Res *wireResult `json:"Res"`

	// Embedded, so a body that ever does carry the verdict at the top level
	// still parses. Res wins when both are there.
	wireResult
}

type wireResult struct {
	EsCorrecto       bool   `json:"EsCorrecto"`
	ErrorMsg         string `json:"ErrorMsg"`
	Error            string `json:"Error"`
	NeedAdminConfirm bool   `json:"NeedAdminConfirm"`
}

func (w wireAction) result() wireResult {
	if w.Res != nil {
		return *w.Res
	}
	return w.wireResult
}

func (w wireResult) message() string {
	switch {
	case w.ErrorMsg != "":
		return w.ErrorMsg
	case w.Error != "":
		return w.Error
	default:
		return ""
	}
}
