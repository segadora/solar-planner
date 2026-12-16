// The vehicleattributes endpoint answers with a protobuf VEPUpdate: a map of
// attribute name → VehicleAttributeStatus. Decoding the full message with
// generated protobuf code would pull in hundreds of kilobytes for the dozens
// of attributes the car reports; this file instead walks the wire format and
// keeps only what the planner shows (soc, rangeelectric and the attribute's
// timestamp). Unknown fields are skipped per the protobuf rules, so new
// attributes and messages stay decodable.
//
// Field numbers from Mercedes' vehicle-events.proto, checked against the
// descriptor embedded in mbapi2020's generated vehicle_events_pb2.py:
//
//	VEPUpdate.vin                  =  2 (string)
//	VEPUpdate.attributes           = 11 (repeated map entry)
//	  entry.key                    =  1 (string)
//	  entry.value                  =  2 (VehicleAttributeStatus)
//	VEPUpdate.emit_timestamp_in_ms = 14
//	VehicleAttributeStatus.timestamp       =  1 (seconds)
//	VehicleAttributeStatus.status          =  3 (0 = valid; anything else
//	                                             means the car has no value)
//	VehicleAttributeStatus.int_value       =  4
//	VehicleAttributeStatus.bool_value      =  5
//	VehicleAttributeStatus.string_value    =  6
//	VehicleAttributeStatus.double_value    =  7 (fixed64)
//	VehicleAttributeStatus.nil_value       =  8
//	VehicleAttributeStatus.timestamp_in_ms = 10
//	VehicleAttributeStatus.charge_programs_value = 31 (ChargeProgramsValue)
//	  ChargeProgramsValue.charge_program_parameters = 1 (repeated)
//	    ChargeProgramParameters.charge_program      = 1 (enum ChargeProgram)
//	    ChargeProgramParameters.max_soc             = 2 (int32, %)
package mercedes

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

type attribute struct {
	intVal    int64
	hasInt    bool
	doubleVal float64
	hasDouble bool
	boolVal   bool
	strVal    string
	isNil     bool            // nil_value: the car explicitly reports no value
	status    int64           // 0 = valid
	atMs      int64           // when the value changed in the car, ms (0 = unknown)
	programs  []chargeProgram // charge_programs_value (the chargePrograms attribute)
}

// chargeProgram is one entry of the chargePrograms attribute: a charge
// program (0 default, 1 instant, 2 home, 3 work) and the charge limit the
// owner set for it in the app.
type chargeProgram struct {
	program int64
	maxSOC  int64
}

func decodeChargePrograms(b []byte) ([]chargeProgram, error) {
	var out []chargeProgram
	err := walk(b, func(field, wire int, val []byte) error {
		if field != 1 || wire != 2 {
			return nil
		}
		var p chargeProgram
		err := walk(val, func(f, w int, v []byte) error {
			switch {
			case f == 1 && w == 0:
				p.program = parseInt(v)
			case f == 2 && w == 0:
				p.maxSOC = parseInt(v)
			}
			return nil
		})
		out = append(out, p)
		return err
	})
	return out, err
}

// number is the attribute's numeric value, false when the car reported none
// (a status other than valid, an explicit nil, or no numeric field at all).
func (a attribute) number() (float64, bool) {
	if a.status != 0 || a.isNil {
		return 0, false
	}
	switch {
	case a.hasInt:
		return float64(a.intVal), true
	case a.hasDouble && !math.IsNaN(a.doubleVal) && !math.IsInf(a.doubleVal, 0):
		return a.doubleVal, true
	}
	return 0, false
}

type update struct {
	vin   string
	at    int64 // emit_timestamp_in_ms
	attrs map[string]attribute
}

func decodeUpdate(b []byte) (update, error) {
	var u update
	u.attrs = map[string]attribute{}
	// Field 11 carries the map entries; field 2 the VIN; field 14 the
	// timestamp. Nothing else is interesting at the top level.
	err := walk(b, func(field int, wire int, val []byte) error {
		switch {
		case field == 2 && wire == 2:
			u.vin = string(val)
		case field == 14 && wire == 0:
			u.at = parseInt(val)
		case field == 11 && wire == 2:
			k, a, err := decodeEntry(val)
			if err != nil {
				return err
			}
			u.attrs[k] = a
		}
		return nil
	})
	if err != nil {
		return u, fmt.Errorf("bad vehicle state: %w", err)
	}
	return u, nil
}

// decodeEntry decodes one map entry into its key and attribute value.
func decodeEntry(b []byte) (string, attribute, error) {
	var key string
	var a attribute
	err := walk(b, func(field, wire int, val []byte) error {
		switch {
		case field == 1 && wire == 2:
			key = string(val)
		case field == 2 && wire == 2:
			var sec int64
			err := walk(val, func(f, w int, v []byte) error {
				switch {
				case f == 1 && w == 0:
					sec = parseInt(v)
				case f == 3 && w == 0:
					a.status = parseInt(v)
				case f == 4 && w == 0:
					a.intVal, a.hasInt = parseInt(v), true
				case f == 5 && w == 0:
					a.boolVal = parseInt(v) != 0
				case f == 6 && w == 2:
					a.strVal = string(v)
				case f == 7 && w == 1:
					a.doubleVal, a.hasDouble = math.Float64frombits(binary.LittleEndian.Uint64(v)), true
				case f == 8 && w == 0:
					a.isNil = parseInt(v) != 0
				case f == 10 && w == 0:
					a.atMs = parseInt(v)
				case f == 31 && w == 2:
					ps, err := decodeChargePrograms(v)
					if err != nil {
						return err
					}
					a.programs = ps
				}
				return nil
			})
			if a.atMs == 0 && sec > 0 {
				a.atMs = sec * 1000
			}
			return err
		}
		return nil
	})
	if err != nil {
		return "", a, fmt.Errorf("bad attribute entry: %w", err)
	}
	return key, a, nil
}

// walk walks one protobuf message's fields, calling fn for each. Wire types:
// 0 varint, 1 64-bit, 2 length-delimited, 5 32-bit; groups (3, 4) are not
// produced by modern proto3 messages and error out.
func walk(b []byte, fn func(field, wire int, val []byte) error) error {
	for i := 0; i < len(b); {
		tag, n := varint(b[i:])
		if n == 0 {
			return errors.New("truncated tag")
		}
		i += n
		field, wire := int(tag>>3), int(tag&7)
		switch wire {
		case 0: // varint
			v, n := varint(b[i:])
			if n == 0 {
				return fmt.Errorf("truncated field %d", field)
			}
			// The value is re-encoded as bytes so one callback shape serves
			// both wire kinds; parseInt reads it back.
			i += n
			var buf [10]byte
			m := putVarint(buf[:], v)
			if err := fn(field, wire, buf[:m]); err != nil {
				return err
			}
		case 1: // 64-bit fixed
			if i+8 > len(b) {
				return fmt.Errorf("truncated field %d", field)
			}
			if err := fn(field, wire, b[i:i+8]); err != nil {
				return err
			}
			i += 8
		case 2: // length-delimited
			l, n := varint(b[i:])
			if n == 0 || i+n+int(l) > len(b) {
				return fmt.Errorf("truncated field %d", field)
			}
			i += n
			if err := fn(field, wire, b[i:i+int(l)]); err != nil {
				return err
			}
			i += int(l)
		case 5: // 32-bit fixed
			if i+4 > len(b) {
				return fmt.Errorf("truncated field %d", field)
			}
			if err := fn(field, wire, b[i:i+4]); err != nil {
				return err
			}
			i += 4
		default:
			return fmt.Errorf("field %d: unsupported wire type %d", field, wire)
		}
	}
	return nil
}

func varint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			return v, i + 1
		}
	}
	return 0, 0
}

func putVarint(buf []byte, v uint64) int {
	n := 0
	for v >= 0x80 {
		buf[n] = byte(v) | 0x80
		v >>= 7
		n++
	}
	buf[n] = byte(v)
	return n + 1
}

func parseInt(b []byte) int64 {
	v, _ := varint(b)
	return int64(v)
}
