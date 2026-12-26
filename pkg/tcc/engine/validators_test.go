package engine

import (
	"strings"
	"testing"
)

func TestIsVariableName(t *testing.T) {
	attr := &Attribute{}
	option := IsVariableName()
	option(attr)

	type testCase struct {
		val     string
		isValid bool
	}
	tests := []testCase{
		{"validVarName", true},
		{"_validVarName", true},
		{"2invalidVarName", false},
		{"validVarName!", false},
		{"ValidVarName", true},
		{"valid-Var-Name", false},
	}

	for _, test := range tests {
		err := attr.Validator(test.val)
		if test.isValid && err != nil {
			t.Errorf("Expected variable name '%s' to be valid, but got error: %v", test.val, err)
		}
		if !test.isValid && err == nil {
			t.Errorf("Expected variable name '%s' to be invalid, but got no error", test.val)
		}
	}
}

func TestIsUUID(t *testing.T) {
	attr := &Attribute{}
	IsUUID()(attr)

	type testCase struct {
		val     string
		isValid bool
	}
	tests := []testCase{
		{"0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192", true},
		{"0190F3A4-7C1E-7D2A-9B3C-4D5E6F708192", false},
		{"0190f3a47c1e7d2a9b3c4d5e6f708192", false},
		{"{0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192}", false},
		{"urn:uuid:0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192", false},
		{"0190f3a4-7c1e-7d2a-9b3c-4d5e6f70819B", false},
		{"QmYwAPJzv5CZsnA625s3Xf2nemtYgPpHdWEz79ojWnPbdG", false},
		{"invalid", false},
	}

	for _, test := range tests {
		err := attr.Validator(test.val)
		if test.isValid && err != nil {
			t.Errorf("Expected UUID '%s' to be valid, but got error: %v", test.val, err)
		}
		if !test.isValid && err == nil {
			t.Errorf("Expected UUID '%s' to be invalid, but got no error", test.val)
		}
	}
	err := attr.Validator("0190F3A4-7C1E-7D2A-9B3C-4D5E6F708192")
	if err == nil || !strings.Contains(err.Error(), "write it 0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192") {
		t.Errorf("a uuid spelled another way names its one spelling, got %v", err)
	}
}

func TestInSet(t *testing.T) {
	attr := &Attribute{}
	option := InSet("test", "sample")
	option(attr)

	type testCase struct {
		val     string
		isValid bool
	}
	tests := []testCase{
		{"test", true},
		{"notInSet", false},
	}

	for _, test := range tests {
		err := attr.Validator(test.val)
		if test.isValid && err != nil {
			t.Errorf("Expected value '%s' to be in set, but got error: %v", test.val, err)
		}
		if !test.isValid && err == nil {
			t.Errorf("Expected value '%s' not to be in set, but got no error", test.val)
		}
	}

	// the refusal names the value and every one that would have been accepted
	if err := attr.Validator("notInSet"); err == nil || err.Error() != `invalid value "notInSet"; valid values here: test, sample` {
		t.Errorf("a refusal that does not name the set: %v", err)
	}
	numbers := &Attribute{}
	InSet(0, 16, 32)(numbers)
	if err := numbers.Validator(8); err == nil || err.Error() != "invalid value 8; valid values here: 0, 16, 32" {
		t.Errorf("a number is shown as itself, not quoted: %v", err)
	}
}

func TestIsFqdn(t *testing.T) {
	attr := &Attribute{}
	option := IsFqdn()
	option(attr)

	type testCase struct {
		val     string
		isValid bool
	}
	tests := []testCase{
		{"example.com", true},
		{"subdomain.example.com", true},
		{"just_a_string", true},
		{".dotprefix.com", false},
		{"double..dot.com", false},
		{".start.dot.com", false},
		{"dotends.com.", true},
	}

	for _, test := range tests {
		err := attr.Validator(test.val)
		if test.isValid && err != nil {
			t.Errorf("Expected domain '%s' to be valid, but got error: %v", test.val, err)
		}
		if !test.isValid && err == nil {
			t.Errorf("Expected domain '%s' to be invalid, but got no error", test.val)
		}
	}
}

func TestMinInt(t *testing.T) {
	attr := &Attribute{}
	option := MinInt(1)
	option(attr)

	type testCase struct {
		val     int
		isValid bool
	}
	tests := []testCase{
		{1, true},
		{2, true},
		{3, true},
		{0, false},
		{-1, false},
	}

	for _, test := range tests {
		err := attr.Validator(test.val)
		if test.isValid && err != nil {
			t.Errorf("Expected MinInt(1) to accept %d, but got error: %v", test.val, err)
		}
		if !test.isValid && err == nil {
			t.Errorf("Expected MinInt(1) to reject %d, but got no error", test.val)
		}
	}
}

// A size has a floor as a number has: below it, or not a size at all, is refused,
// on its own or on a Bytes attribute, whose own check runs first.
func TestMinBytes(t *testing.T) {
	alone := &Attribute{}
	MinBytes(1)(alone)
	sized := Bytes("size", MinBytes(1))

	type testCase struct {
		val, refused string
	}
	for _, test := range []testCase{
		{"1B", ""},
		{"64MB", ""},
		{"1GiB", ""},
		{"0B", "must be at least 1 bytes"},
		{"0", "must be at least 1 bytes"},
		{"banana", "invalid size"},
	} {
		for _, attr := range []*Attribute{alone, sized} {
			err := attr.Validator(test.val)
			if test.refused == "" && err != nil {
				t.Errorf("Expected MinBytes(1) to accept %q, but got error: %v", test.val, err)
			}
			if test.refused != "" && (err == nil || !strings.Contains(err.Error(), test.refused)) {
				t.Errorf("Expected MinBytes(1) to refuse %q with %q, but got: %v", test.val, test.refused, err)
			}
		}
	}

	if err := Bytes("size").Validator("0B"); err != nil {
		t.Errorf("Expected a Bytes attribute with no floor to accept 0B, but got error: %v", err)
	}
}

func TestIsDomainName(t *testing.T) {
	type testCase struct {
		domain   string
		expected bool
	}
	tests := []testCase{
		{"example.com", true},
		{"sub.example.com", true},
		{"a.b.c.d.example.com", true},
		{"example.co.uk", true},
		{"", false},
		{".", true},             // Root domain is valid (see golang.org/issue/45715)
		{"example..com", false}, // Double dot
		{"-example.com", false}, // Starts with hyphen
		{"example-.com", false}, // Ends with hyphen in label
		{"example.com-", false}, // Ends with hyphen
		{".example.com", false}, // Starts with dot
		{"example@com", false},  // Special characters
		{"example com", false},  // Space
		{"example\tcom", false}, // Tab
	}

	for _, test := range tests {
		result := isDomainName(test.domain)
		if result != test.expected {
			t.Errorf("Expected isDomainName(%q) to be %v, got %v", test.domain, test.expected, result)
		}
	}

	longDomain := "a." + string(make([]byte, 250)) + ".com"
	if len(longDomain) > 254 {
		if isDomainName(longDomain) {
			t.Error("Expected long domain (>254 chars) to be invalid")
		}
	}
}
