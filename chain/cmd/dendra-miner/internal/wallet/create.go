package wallet

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Asked is how many words the creation asks back, drawn at random (decision 3).
const Asked = 3

// Rounds bounds how many times the words are shown again after a wrong answer.
const Rounds = 3

// ErrNotWritten is the end of a creation whose words were not given back: no wallet is kept, and its address is not
// returned, so nothing is registered for a phrase nobody holds.
var ErrNotWritten = errors.New("the words asked back were not the ones shown: no wallet was created, and nothing was written")

// Pick is the draw of the positions asked back; a variable so that a test can know them.
var Pick = func(n, k int) ([]int, error) {
	seen := map[int]bool{}
	var out []int
	for len(out) < k {
		v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
		if err != nil {
			return nil, errors.New("no randomness could be read to draw the words asked back")
		}
		i := int(v.Int64())
		if !seen[i] {
			seen[i] = true
			out = append(out, i)
		}
	}
	return out, nil
}

// Create makes a new wallet on t: it shows its 24 words and its address once, asks Asked of them back, and returns the
// address only. The words go to t and nowhere else; the key is derived for the address and cleared at once. Nothing
// is signed here: a new wallet holds no funds, so its registration is signed later (Sign), once it is funded.
func Create(t Terminal) (string, error) {
	words, err := NewPhrase()
	if err != nil {
		return "", err
	}
	addr, err := Address(words)
	if err != nil {
		return "", err
	}
	for round := 1; round <= Rounds; round++ {
		show(t, words, addr)
		if _, err := t.Line("Press Enter once the 24 words are written down. "); err != nil {
			return "", err
		}
		fmt.Fprint(t, ClearScreen)
		ok, err := quiz(t, words)
		if err != nil {
			return "", err
		}
		if ok {
			fmt.Fprintf(t, "The words are written down. The wallet is %s.\n", addr)
			fmt.Fprintln(t, "No word and no key of it was written on this machine: keep the paper safe, it is the only copy.")
			return addr, nil
		}
		if round < Rounds {
			fmt.Fprintln(t, "A word is not the one shown: the words are shown again.")
		}
	}
	return "", ErrNotWritten
}

// show writes the phrase on the terminal, numbered, four to a line.
func show(t Terminal, words []string, addr string) {
	fmt.Fprintln(t, "")
	fmt.Fprintln(t, "The 24 words of your new wallet. Write them down on paper, in order, now. They are shown on")
	fmt.Fprintln(t, "this terminal only, this once: whoever holds them holds the wallet, its stake and its income,")
	fmt.Fprintln(t, "and without them a lost wallet cannot be rebuilt. Type them only into this kit or the site's wallet, https://app.dendranetwork.com/wallet/, never into another website or a chat.")
	fmt.Fprintln(t, "")
	for i := 0; i < len(words); i += 4 {
		var cells []string
		for j := i; j < i+4 && j < len(words); j++ {
			cells = append(cells, fmt.Sprintf("%2d. %-10s", j+1, words[j]))
		}
		fmt.Fprintln(t, "   "+strings.Join(cells, " "))
	}
	fmt.Fprintln(t, "")
	fmt.Fprintf(t, "Its address (public, not secret): %s\n", addr)
	fmt.Fprintln(t, "")
}

// quiz asks Asked words back, drawn at random; true when each is the one shown.
func quiz(t Terminal, words []string) (bool, error) {
	at, err := Pick(len(words), Asked)
	if err != nil {
		return false, err
	}
	fmt.Fprintf(t, "Type back %d of the words, as written on your paper (they are not shown as you type).\n", Asked)
	good := 1
	for _, i := range at {
		got, err := t.Hidden(fmt.Sprintf("  word %d: ", i+1))
		if err != nil {
			return false, err
		}
		good &= subtle.ConstantTimeCompare([]byte(got), []byte(words[i]))
	}
	return good == 1, nil
}

// ReadPhrase reads the 24 words of an existing wallet on t, one by one and not shown, each checked against the list as
// it is typed; then the checksum of the whole. Two attempts at the whole phrase.
func ReadPhrase(t Terminal) ([]string, error) {
	fmt.Fprintln(t, "Type the 24 words of the wallet, one at a time (they are not shown as you type). They are held")
	fmt.Fprintln(t, "in this process's memory for the signature, then cleared; none is written anywhere.")
	for attempt := 1; attempt <= 2; attempt++ {
		words := make([]string, 0, Words)
		for len(words) < Words {
			w, err := t.Hidden(fmt.Sprintf("  word %d of %d: ", len(words)+1, Words))
			if err != nil {
				return nil, err
			}
			if !IsWord(w) {
				fmt.Fprintf(t, "  that is not a word of the list: type word %d again.\n", len(words)+1)
				continue
			}
			words = append(words, w)
		}
		if _, err := Address(words); err == nil {
			return words, nil
		} else if !errors.Is(err, ErrChecksum) {
			return nil, err
		}
		fmt.Fprintln(t, ErrChecksum.Error()+".")
		if attempt == 1 {
			fmt.Fprintln(t, "Type the 24 words again, from the first.")
		}
	}
	return nil, ErrChecksum
}
