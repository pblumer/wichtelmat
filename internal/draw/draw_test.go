package draw

import (
	"errors"
	"math/rand/v2"
	"testing"
)

func testIntn(seed uint64) Intn {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	return func(n int) int { return r.IntN(n) }
}

// pairs baut eine gegenseitige Ausnahmefunktion aus ungeordneten Paaren.
func pairs(ps ...[2]int) func(int, int) bool {
	set := map[[2]int]bool{}
	for _, p := range ps {
		set[[2]int{p[0], p[1]}] = true
		set[[2]int{p[1], p[0]}] = true
	}
	return func(i, j int) bool { return set[[2]int{i, j}] }
}

func checkValid(t *testing.T, a []int, n int, forbidden func(int, int) bool) {
	t.Helper()
	if len(a) != n {
		t.Fatalf("Länge %d, erwartet %d", len(a), n)
	}
	seen := make([]bool, n)
	for i, j := range a {
		if j < 0 || j >= n {
			t.Fatalf("a[%d]=%d ausserhalb des Bereichs", i, j)
		}
		if i == j {
			t.Fatalf("%d beschenkt sich selbst", i)
		}
		if seen[j] {
			t.Fatalf("%d wird mehrfach beschenkt", j)
		}
		seen[j] = true
		if forbidden != nil && forbidden(i, j) {
			t.Fatalf("Ausnahme verletzt: %d -> %d", i, j)
		}
	}
}

func TestAssignWithoutExclusions(t *testing.T) {
	for n := 2; n <= 40; n++ {
		for seed := uint64(1); seed <= 20; seed++ {
			a, err := Assign(n, nil, testIntn(seed))
			if err != nil {
				t.Fatalf("n=%d seed=%d: %v", n, seed, err)
			}
			checkValid(t, a, n, nil)
		}
	}
}

func TestAssignTooFew(t *testing.T) {
	for _, n := range []int{0, 1} {
		if _, err := Assign(n, nil, testIntn(1)); !errors.Is(err, ErrImpossible) {
			t.Fatalf("n=%d: erwartet ErrImpossible, erhalten %v", n, err)
		}
	}
}

func TestAssignRespectsExclusions(t *testing.T) {
	// Vier Paare, die sich gegenseitig nicht ziehen dürfen.
	forbidden := pairs([2]int{0, 1}, [2]int{2, 3}, [2]int{4, 5}, [2]int{6, 7})
	for seed := uint64(1); seed <= 200; seed++ {
		a, err := Assign(8, forbidden, testIntn(seed))
		if err != nil {
			t.Fatalf("seed=%d: %v", seed, err)
		}
		checkValid(t, a, 8, forbidden)
	}
}

func TestAssignImpossible(t *testing.T) {
	// Bei drei Personen macht bereits eine einzige Ausnahme die Auslosung
	// unmöglich: 0 und 1 müssten beide 2 beschenken.
	forbidden := pairs([2]int{0, 1})
	if _, err := Assign(3, forbidden, testIntn(1)); !errors.Is(err, ErrImpossible) {
		t.Fatalf("erwartet ErrImpossible, erhalten %v", err)
	}
	if Feasible(3, forbidden) {
		t.Fatal("Feasible meldet fälschlich true")
	}
	if !Feasible(3, nil) {
		t.Fatal("Feasible meldet fälschlich false")
	}
}

// TestAssignFallback erzwingt den Matching-Pfad: Es ist genau eine einzige
// Zuordnung gültig (ein Zyklus über alle), die die Verwerfungsstichprobe bei
// n=30 praktisch nie trifft.
func TestAssignFallback(t *testing.T) {
	const n = 30
	forbidden := func(i, j int) bool { return j != (i+1)%n }
	a, err := Assign(n, forbidden, testIntn(7))
	if err != nil {
		t.Fatal(err)
	}
	checkValid(t, a, n, forbidden)
	if !Feasible(n, forbidden) {
		t.Fatal("Feasible meldet fälschlich false")
	}
}

// TestAssignUniform prüft die Gleichverteilung an einem kleinen Fall: Für
// n=4 gibt es 9 fixpunktfreie Permutationen.
func TestAssignUniform(t *testing.T) {
	const runs = 90000
	counts := map[[4]int]int{}
	intn := testIntn(42)
	for i := 0; i < runs; i++ {
		a, err := Assign(4, nil, intn)
		if err != nil {
			t.Fatal(err)
		}
		counts[[4]int{a[0], a[1], a[2], a[3]}]++
	}
	if len(counts) != 9 {
		t.Fatalf("%d verschiedene Zuordnungen, erwartet 9", len(counts))
	}
	expected := runs / 9
	for perm, c := range counts {
		if c < expected*93/100 || c > expected*107/100 {
			t.Errorf("Zuordnung %v: %d Treffer, erwartet etwa %d", perm, c, expected)
		}
	}
}

func TestCryptoIntnRange(t *testing.T) {
	for i := 0; i < 1000; i++ {
		if v := CryptoIntn(5); v < 0 || v >= 5 {
			t.Fatalf("Wert %d ausserhalb [0,5)", v)
		}
	}
}
