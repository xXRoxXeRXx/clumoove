package db

import (
	"reflect"
	"testing"
)

func TestStringMapValueAndScan(t *testing.T) {
	var nilMap StringMap
	val, err := nilMap.Value()
	if err != nil {
		t.Fatalf("nil StringMap.Value() error: %v", err)
	}
	if val != nil {
		t.Fatalf("nil StringMap.Value() = %v, want nil", val)
	}

	input := StringMap{
		"/Gesendete Objekte": "/Sent Items",
		"/Entwürfe":          "/Drafts",
	}
	val, err = input.Value()
	if err != nil {
		t.Fatalf("StringMap.Value() error: %v", err)
	}

	var decoded StringMap
	if err := decoded.Scan(val); err != nil {
		t.Fatalf("StringMap.Scan([]byte) error: %v", err)
	}
	if !reflect.DeepEqual(decoded, input) {
		t.Fatalf("decoded = %v, want %v", decoded, input)
	}

	var fromNil StringMap = StringMap{"/a": "/b"}
	if err := fromNil.Scan(nil); err != nil {
		t.Fatalf("StringMap.Scan(nil) error: %v", err)
	}
	if fromNil != nil {
		t.Fatalf("after Scan(nil), got %v, want nil", fromNil)
	}
}
