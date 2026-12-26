package sparkplug

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// decodeExternal decodes a payload written by an external Sparkplug library
// (see testdata/generate.py).
func decodeExternal(t *testing.T, name string) *DecodedPayload {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodePayload(data, 50)
	if err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	return got
}

func TestDecodeExternalNBIRTH(t *testing.T) {
	const at = int64(1700000000001)
	want := &DecodedPayload{
		Timestamp: 1700000000000,
		Seq:       7,
		Metrics: []DecodedMetric{
			{Name: "bdSeq", Datatype: "Int64", Value: int64(3), Timestamp: at},
			{Name: "Node Control/Rebirth", Datatype: "Boolean", Value: false, Timestamp: at},
			{Name: "int8", Datatype: "Int8", Value: int64(-8), Timestamp: at},
			{Name: "int16", Datatype: "Int16", Value: int64(-1600), Timestamp: at},
			{Name: "int32", Datatype: "Int32", Value: int64(-320000), Timestamp: at},
			{Name: "int64", Datatype: "Int64", Value: int64(-6400000000), Timestamp: at},
			{Name: "uint8", Datatype: "UInt8", Value: uint64(200), Timestamp: at},
			{Name: "uint16", Datatype: "UInt16", Value: uint64(60000), Timestamp: at},
			{Name: "uint32", Datatype: "UInt32", Value: uint64(4000000000), Timestamp: at},
			{Name: "uint64", Datatype: "UInt64", Value: uint64(9000000000), Timestamp: at},
			{Name: "float", Alias: 12, Datatype: "Float", Value: float32(21.5), Timestamp: at},
			{Name: "double", Datatype: "Double", Value: 2.718281828, Timestamp: at},
			{Name: "string", Datatype: "String", Value: "línea 1", Timestamp: at},
			{Name: "text", Datatype: "Text", Value: "running", Timestamp: at},
			{Name: "bytes", Datatype: "Bytes", Value: []byte{0x00, 0x01, 0xff}, Timestamp: at},
			{Name: "null", Datatype: "Int32", Timestamp: at, IsNull: true},
		},
	}
	got := decodeExternal(t, "nbirth.bin")
	if got.Timestamp != want.Timestamp || got.Seq != want.Seq || got.Truncated {
		t.Errorf("payload = timestamp %d seq %d truncated %t, want %d %d false", got.Timestamp, got.Seq, got.Truncated, want.Timestamp, want.Seq)
	}
	if len(got.Metrics) != len(want.Metrics) {
		t.Fatalf("decoded %d metrics, want %d", len(got.Metrics), len(want.Metrics))
	}
	for i := range want.Metrics {
		if !reflect.DeepEqual(got.Metrics[i], want.Metrics[i]) {
			t.Errorf("metric %d = %#v, want %#v", i, got.Metrics[i], want.Metrics[i])
		}
	}
}

func TestDecodeExternalNDATAWithAliasOnly(t *testing.T) {
	got := decodeExternal(t, "ndata_alias.bin")
	want := []DecodedMetric{{Alias: 12, Value: float32(22.25), Timestamp: 1700000001001}}
	if got.Seq != 8 || !reflect.DeepEqual(got.Metrics, want) {
		t.Errorf("payload = %+v, want seq 8 and %+v", got, want)
	}
}

// A NaN must not make the broker event impossible to encode as JSON.
func TestDecodeExternalNonFiniteNumbersStayEncodable(t *testing.T) {
	got := decodeExternal(t, "dbirth_non_finite.bin")
	if _, err := json.Marshal(got); err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if len(got.Metrics) != 2 || got.Metrics[0].Value != "NaN" || got.Metrics[1].Value != "+Inf" {
		t.Errorf("metrics = %+v, want NaN and +Inf", got.Metrics)
	}
}
