package agentmail

import (
	"crypto/rand"
	"fmt"
	"math/big"
)

// generatePassword returns a random mailbox password for a provisioned
// agent mailbox. Mailcow checks supplied passwords against its password
// policy (minimum length + character classes); the generator satisfies the
// strict reading — 20 characters with a guaranteed uppercase, lowercase,
// digit, and special — so any sane policy passes. The alphabets exclude
// look-alikes (0/O, 1/l/I) and shell/quote-active characters: the password
// lands in logs-adjacent admin surfaces and in AUTH literals, where those
// bytes only create confusion.
func generatePassword() (string, error) {
	const upper = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	const lower = "abcdefghijkmnpqrstuvwxyz"
	const digit = "23456789"
	const special = "!@#$%^&*()-_=+[]{};:.,?"
	const length = 20

	pick := func(alpha string) (byte, error) {
		n, err := randInt(len(alpha))
		if err != nil {
			return 0, err
		}
		return alpha[n], nil
	}
	// One guaranteed member of each class first (the policy's four classes),
	// the rest from the combined alphabet.
	var b [length]byte
	classes := []string{upper, lower, digit, special}
	for i, c := range classes {
		ch, err := pick(c)
		if err != nil {
			return "", err
		}
		b[i] = ch
	}
	all := upper + lower + digit + special
	for i := len(classes); i < length; i++ {
		ch, err := pick(all)
		if err != nil {
			return "", err
		}
		b[i] = ch
	}
	// Fisher-Yates shuffle (crypto/rand per step — the positions must not be
	// predictable from the class guarantees above).
	for i := length - 1; i > 0; i-- {
		j, err := randInt(i + 1)
		if err != nil {
			return "", err
		}
		b[i], b[j] = b[j], b[i]
	}
	return string(b[:]), nil
}

// randInt returns a uniform random int in [0, n).
func randInt(n int) (int, error) {
	m, err := rand.Int(rand.Reader, new(big.Int).SetUint64(uint64(n)))
	if err != nil {
		return 0, fmt.Errorf("agent mail: password randomness: %w", err)
	}
	return int(m.Uint64()), nil
}
