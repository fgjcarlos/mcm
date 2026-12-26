package sparkplug

import (
	"errors"
	"math"
	"strconv"

	"google.golang.org/protobuf/encoding/protowire"
)

const maxPayloadSize = 1024 * 1024 // 1 MB

// DecodedPayload holds the decoded content of a Sparkplug B protobuf payload.
type DecodedPayload struct {
	Timestamp int64           `json:"timestamp"`
	Seq       uint64          `json:"seq"`
	Metrics   []DecodedMetric `json:"metrics"`
	Truncated bool            `json:"truncated"`
}

// DecodedMetric holds the decoded fields from a single Sparkplug B Metric message.
type DecodedMetric struct {
	Name      string `json:"name"`
	Alias     uint64 `json:"alias,omitempty"`
	Datatype  string `json:"datatype"`
	Value     any    `json:"value"`
	Timestamp int64  `json:"timestamp,omitempty"`
	IsNull    bool   `json:"is_null,omitempty"`
}

// datatypeNames maps Sparkplug B datatype IDs to human-readable strings.
// Reference: enum DataType of sparkplug_b.proto (Eclipse Tahu).
var datatypeNames = map[uint32]string{
	1:  "Int8",
	2:  "Int16",
	3:  "Int32",
	4:  "Int64",
	5:  "UInt8",
	6:  "UInt16",
	7:  "UInt32",
	8:  "UInt64",
	9:  "Float",
	10: "Double",
	11: "Boolean",
	12: "String",
	13: "DateTime",
	14: "Text",
	15: "UUID",
	16: "DataSet",
	17: "Bytes",
	18: "File",
	19: "Template",
	20: "PropertySet",
	21: "PropertySetList",
	22: "Int8Array",
	23: "Int16Array",
	24: "Int32Array",
	25: "Int64Array",
	26: "UInt8Array",
	27: "UInt16Array",
	28: "UInt32Array",
	29: "UInt64Array",
	30: "FloatArray",
	31: "DoubleArray",
	32: "BooleanArray",
	33: "StringArray",
	34: "DateTimeArray",
}

// datatypeName returns the human-readable name for a Sparkplug B datatype ID.
func datatypeName(dt uint32) string {
	if name, ok := datatypeNames[dt]; ok {
		return name
	}
	return "Unknown"
}

// DecodePayload parses a Sparkplug B protobuf payload using raw wire-format
// decoding (no generated protobuf types required). It extracts the top-level
// Payload fields (timestamp, seq) and up to maxMetrics Metric sub-messages.
//
// Returns an error for empty or oversized payloads and for malformed wire data.
// When the number of encoded metrics exceeds maxMetrics, the Truncated field is
// set to true and only the first maxMetrics metrics are returned.
func DecodePayload(data []byte, maxMetrics int) (*DecodedPayload, error) {
	if len(data) == 0 {
		return nil, errors.New("sparkplug: empty payload")
	}
	if len(data) > maxPayloadSize {
		return nil, errors.New("sparkplug: payload exceeds 1 MB limit")
	}
	if maxMetrics <= 0 {
		maxMetrics = 50
	}

	result := &DecodedPayload{}
	var rawMetrics [][]byte

	// Parse the top-level Payload message wire format.
	// Field numbers of org.eclipse.tahu.protobuf.Payload (sparkplug_b.proto):
	//   1  = uint64 timestamp
	//   2  = repeated Metric metrics
	//   3  = uint64 seq
	//   4  = string uuid (ignored)
	//   5  = bytes body (ignored)
	b := data
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, errors.New("sparkplug: corrupt tag in payload")
		}
		b = b[n:]

		switch {
		case num == 1 && typ == protowire.VarintType:
			// timestamp
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return nil, errors.New("sparkplug: corrupt timestamp field")
			}
			result.Timestamp = int64(v)
			b = b[n:]

		case num == 3 && typ == protowire.VarintType:
			// seq
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return nil, errors.New("sparkplug: corrupt seq field")
			}
			result.Seq = v
			b = b[n:]

		case num == 2 && typ == protowire.BytesType:
			// repeated Metric
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, errors.New("sparkplug: corrupt metric field")
			}
			// Keep a copy of the bytes for later parsing
			rawMetrics = append(rawMetrics, append([]byte(nil), v...))
			b = b[n:]

		default:
			// Skip unknown or unrequested fields
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return nil, errors.New("sparkplug: corrupt unknown field")
			}
			b = b[n:]
		}
	}

	// Decode metrics, applying the maxMetrics cap
	total := len(rawMetrics)
	if total > maxMetrics {
		rawMetrics = rawMetrics[:maxMetrics]
		result.Truncated = true
	}

	result.Metrics = make([]DecodedMetric, 0, len(rawMetrics))
	for _, raw := range rawMetrics {
		m, err := decodeMetric(raw)
		if err != nil {
			// Skip metrics that cannot be decoded; log is not available here so
			// we silently continue — callers should not fail on partial data.
			continue
		}
		result.Metrics = append(result.Metrics, m)
	}

	// If all metrics were skipped due to errors and we had valid metrics, that
	// is acceptable — return what we have. Only fail on structural errors above.
	_ = total
	return result, nil
}

// decodeMetric parses a single Sparkplug B Metric wire message.
// Field numbers of org.eclipse.tahu.protobuf.Payload.Metric (sparkplug_b.proto):
//
//	1  = string name
//	2  = uint64 alias
//	3  = uint64 timestamp
//	4  = uint32 datatype
//	7  = bool is_null
//	10 = uint32 int_value      (Int8 / Int16 / Int32 / UInt8 / UInt16 / UInt32)
//	11 = uint64 long_value     (Int64 / UInt64 / DateTime; some encoders use it for UInt32)
//	12 = float float_value     (Float)
//	13 = double double_value   (Double)
//	14 = bool boolean_value    (Boolean)
//	15 = string string_value   (String / Text / UUID)
//	16 = bytes bytes_value     (Bytes / File / the array types)
//
// Skipped: is_historical (5), is_transient (6), metadata (8), properties (9),
// dataset_value (17), template_value (18) and extension_value (19). A DataSet
// or Template metric is reported with its name and datatype and no value.
func decodeMetric(data []byte) (DecodedMetric, error) {
	var m DecodedMetric
	var datatype uint32
	b := data

	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return DecodedMetric{}, errors.New("sparkplug: corrupt tag in metric")
		}
		b = b[n:]

		switch {
		case num == 1 && typ == protowire.BytesType:
			// name
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric name")
			}
			m.Name = string(v)
			b = b[n:]

		case num == 2 && typ == protowire.VarintType:
			// alias
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric alias")
			}
			m.Alias = v
			b = b[n:]

		case num == 3 && typ == protowire.VarintType:
			// metric timestamp
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric timestamp")
			}
			m.Timestamp = int64(v)
			b = b[n:]

		case num == 4 && typ == protowire.VarintType:
			// datatype
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric datatype")
			}
			datatype = uint32(v)
			m.Datatype = datatypeName(datatype)
			b = b[n:]

		case num == 7 && typ == protowire.VarintType:
			// is_null
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric is_null")
			}
			m.IsNull = v != 0
			b = b[n:]

		case (num == 10 || num == 11) && typ == protowire.VarintType:
			// int_value / long_value: raw until the datatype is known
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric int_value")
			}
			if !m.IsNull {
				m.Value = v
			}
			b = b[n:]

		case num == 12 && typ == protowire.Fixed32Type:
			// float_value
			v, n := protowire.ConsumeFixed32(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric float_value")
			}
			if !m.IsNull {
				m.Value = floatValue(math.Float32frombits(v))
			}
			b = b[n:]

		case num == 13 && typ == protowire.Fixed64Type:
			// double_value
			v, n := protowire.ConsumeFixed64(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric double_value")
			}
			if !m.IsNull {
				m.Value = floatValue(math.Float64frombits(v))
			}
			b = b[n:]

		case num == 14 && typ == protowire.VarintType:
			// boolean_value
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric boolean_value")
			}
			if !m.IsNull {
				m.Value = v != 0
			}
			b = b[n:]

		case num == 15 && typ == protowire.BytesType:
			// string_value
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric string_value")
			}
			if !m.IsNull {
				m.Value = string(v)
			}
			b = b[n:]

		case num == 16 && typ == protowire.BytesType:
			// bytes_value
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt metric bytes_value")
			}
			if !m.IsNull {
				dst := make([]byte, len(v))
				copy(dst, v)
				m.Value = dst
			}
			b = b[n:]

		default:
			// Skip unknown fields
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return DecodedMetric{}, errors.New("sparkplug: corrupt field in metric")
			}
			b = b[n:]
		}
	}

	// Null metrics must not carry a value
	if m.IsNull {
		m.Value = nil
	}
	if raw, ok := m.Value.(uint64); ok {
		m.Value = integerValue(datatype, raw)
	}

	return m, nil
}

// integerValue interprets a raw int_value or long_value. Both fields are
// unsigned, so a negative number arrives as its two's complement; the
// narrowing conversions accept it encoded in its own width or in 32 bits.
func integerValue(datatype uint32, raw uint64) any {
	switch datatype {
	case 1: // Int8
		return int64(int8(raw))
	case 2: // Int16
		return int64(int16(raw))
	case 3: // Int32
		return int64(int32(raw))
	case 4: // Int64
		return int64(raw)
	default:
		return raw
	}
}

// floatValue keeps finite numbers and turns NaN and the infinities into their
// name: JSON has no number for them, and the encoder would reject the whole
// broker event.
func floatValue[T float32 | float64](v T) any {
	if f := float64(v); math.IsNaN(f) || math.IsInf(f, 0) {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return v
}
