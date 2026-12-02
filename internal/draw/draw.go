// Package draw berechnet die Zuordnung «wer beschenkt wen».
//
// Gesucht ist eine Permutation ohne Fixpunkt (niemand zieht sich selbst),
// die zusätzlich alle Ausnahmen einhält. Zyklen beliebiger Länge sind
// erlaubt, daher funktioniert die Auslosung auch mit ungerader Anzahl.
package draw

import (
	"crypto/rand"
	"errors"
	"math/big"
)

// ErrImpossible bedeutet, dass mit den gegebenen Ausnahmen keine gültige
// Zuordnung existiert.
var ErrImpossible = errors.New("keine gültige Zuordnung möglich")

// Intn liefert eine gleichverteilte Zufallszahl in [0, n).
type Intn func(n int) int

// CryptoIntn nutzt den Zufallsgenerator des Betriebssystems.
func CryptoIntn(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		// Ohne Zufallsquelle ist keine faire Auslosung möglich.
		panic("draw: Zufallsquelle nicht verfügbar: " + err.Error())
	}
	return int(v.Int64())
}

// maxAttempts begrenzt die Verwerfungsstichprobe. Ohne Ausnahmen ist rund
// jede dritte Zufallspermutation gültig (1/e); die Grenze wird nur bei sehr
// eng gesetzten Ausnahmen erreicht.
const maxAttempts = 2000

// Assign liefert für n Teilnehmende ein Slice a, in dem a[i] der Index der
// Person ist, die von i beschenkt wird. forbidden(i, j) meldet, dass i nicht
// j beschenken darf; nil bedeutet «keine Ausnahmen».
//
// Zuerst wird per Verwerfungsstichprobe gezogen: Jede gültige Zuordnung ist
// dann exakt gleich wahrscheinlich. Schlägt das wegen enger Ausnahmen fehl,
// liefert ein randomisiertes Matching eine gültige, aber nicht mehr exakt
// gleichverteilte Zuordnung.
func Assign(n int, forbidden func(giver, receiver int) bool, intn Intn) ([]int, error) {
	if n < 2 {
		return nil, ErrImpossible
	}
	allowed := func(i, j int) bool {
		return i != j && (forbidden == nil || !forbidden(i, j))
	}

	perm := make([]int, n)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		for i := range perm {
			perm[i] = i
		}
		shuffle(perm, intn)
		valid := true
		for i, j := range perm {
			if !allowed(i, j) {
				valid = false
				break
			}
		}
		if valid {
			return perm, nil
		}
	}

	if m := match(n, allowed, intn); m != nil {
		return m, nil
	}
	return nil, ErrImpossible
}

// Feasible meldet, ob überhaupt eine gültige Zuordnung existiert.
func Feasible(n int, forbidden func(giver, receiver int) bool) bool {
	if n < 2 {
		return false
	}
	allowed := func(i, j int) bool {
		return i != j && (forbidden == nil || !forbidden(i, j))
	}
	return match(n, allowed, nil) != nil
}

// shuffle ist ein Fisher-Yates-Shuffle.
func shuffle(s []int, intn Intn) {
	for i := len(s) - 1; i > 0; i-- {
		j := intn(i + 1)
		s[i], s[j] = s[j], s[i]
	}
}

// match sucht ein perfektes bipartites Matching Schenkende -> Beschenkte
// (Algorithmus von Kuhn, erweiternde Pfade). Mit intn != nil werden die
// Reihenfolgen zufällig gewählt. Rückgabe nil, wenn kein perfektes Matching
// existiert.
func match(n int, allowed func(i, j int) bool, intn Intn) []int {
	givers := make([]int, n)
	receivers := make([]int, n)
	for i := 0; i < n; i++ {
		givers[i], receivers[i] = i, i
	}
	if intn != nil {
		shuffle(givers, intn)
		shuffle(receivers, intn)
	}

	giverOf := make([]int, n) // giverOf[j] = wer j beschenkt, -1 = noch frei
	for j := range giverOf {
		giverOf[j] = -1
	}

	var try func(i int, seen []bool) bool
	try = func(i int, seen []bool) bool {
		for _, j := range receivers {
			if seen[j] || !allowed(i, j) {
				continue
			}
			seen[j] = true
			if giverOf[j] == -1 || try(giverOf[j], seen) {
				giverOf[j] = i
				return true
			}
		}
		return false
	}

	for _, i := range givers {
		if !try(i, make([]bool, n)) {
			return nil
		}
	}

	result := make([]int, n)
	for j, i := range giverOf {
		result[i] = j
	}
	return result
}
