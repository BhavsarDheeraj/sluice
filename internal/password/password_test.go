package password

import (
	"strings"
	"testing"
)

func TestHashAndVerify(t *testing.T) {
	if Iterations != 600_000 {
		t.Fatalf("default iterations = %d, want 600000", Iterations)
	}
	// One hash at the real work factor proves the default is usable; every
	// other case runs at a low one.
	full, err := Hash("correct horse battery")
	if err != nil || !strings.HasPrefix(full, "pbkdf2-sha256$600000$") || !Verify(full, "correct horse battery") {
		t.Fatalf("full-strength hash = %q, %v", full, err)
	}
	defer func(n int) { Iterations = n }(Iterations)
	Iterations = 1000

	h, err := Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(h, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" || parts[1] != "1000" || len(parts[2]) != 22 || len(parts[3]) != 43 {
		t.Fatalf("hash = %q", h)
	}
	if h2, _ := Hash("correct horse battery"); h2 == h {
		t.Fatal("two hashes of one password share a salt")
	}
	// A hash made at another work factor still verifies.
	Iterations = 2000
	for _, tc := range []struct {
		name, hash, pw string
		want           bool
	}{
		{"match", h, "correct horse battery", true},
		{"full strength", full, "correct horse battery", true},
		{"wrong password", h, "correct horse batterz", false},
		{"empty password", h, "", false},
		{"empty hash", "", "correct horse battery", false},
		{"other scheme", "bcrypt$" + parts[1] + "$" + parts[2] + "$" + parts[3], "correct horse battery", false},
		{"zero iterations", "pbkdf2-sha256$0$" + parts[2] + "$" + parts[3], "correct horse battery", false},
		{"huge iterations", "pbkdf2-sha256$99999999999$" + parts[2] + "$" + parts[3], "correct horse battery", false},
		{"bad salt", "pbkdf2-sha256$1000$!!$" + parts[3], "correct horse battery", false},
		{"empty key", "pbkdf2-sha256$1000$" + parts[2] + "$", "correct horse battery", false},
		{"truncated", strings.Join(parts[:3], "$"), "correct horse battery", false},
	} {
		if got := Verify(tc.hash, tc.pw); got != tc.want {
			t.Errorf("%s: Verify = %v, want %v", tc.name, got, tc.want)
		}
	}
	if Waste("anything at all") {
		t.Fatal("Waste matched")
	}
}

func TestCheckLength(t *testing.T) {
	defer func(n int) { Iterations = n }(Iterations)
	Iterations = 1000
	for _, tc := range []struct {
		pw string
		ok bool
	}{
		{"", false}, {"123456789", false}, {"1234567890", true}, {"пароль-длин", true}, {"ééééééééé", false},
		{strings.Repeat("a", 256), true}, {strings.Repeat("a", 257), false}, {strings.Repeat("é", 256), true},
	} {
		if err := Check(tc.pw); (err == nil) != tc.ok {
			t.Errorf("Check(%d chars) = %v, want ok=%v", len([]rune(tc.pw)), err, tc.ok)
		}
		if _, err := Hash(tc.pw); (err == nil) != tc.ok {
			t.Errorf("Hash(%d chars) = %v, want ok=%v", len([]rune(tc.pw)), err, tc.ok)
		}
	}
}

func TestReadLine(t *testing.T) {
	for in, want := range map[string]string{
		"secret-password\n": "secret-password", "secret-password\r\nsecond line\n": "secret-password",
		"no newline": "no newline", " spaces kept \n": " spaces kept ", "": "", "\n": "",
	} {
		if got := ReadLine([]byte(in)); got != want {
			t.Errorf("ReadLine(%q) = %q, want %q", in, got, want)
		}
	}
}
