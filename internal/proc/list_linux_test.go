package proc

import "testing"

func TestParseStat(t *testing.T) {
	// The command name may contain spaces and parentheses.
	line := "4242 (we (ird) name) S 77 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 10 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0"
	p, err := parseStat([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if p.PPID != 77 || p.Start != 987654 || p.Zombie {
		t.Fatalf("got %+v", p)
	}
	z, err := parseStat([]byte("5 (x) Z 1 5 5 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 42 0 0"))
	if err != nil || !z.Zombie || z.Start != 42 {
		t.Fatalf("zombie: %+v %v", z, err)
	}
	if _, err := parseStat([]byte("garbage")); err == nil {
		t.Fatal("garbage accepted")
	}
}
