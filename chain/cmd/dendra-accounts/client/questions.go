package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	prng "math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const questionSecretSize = 32
const sharedQuestionWindow = time.Hour

func (s *state) saveQuestionSecret(path string) error {
	if len(s.QuestionSecret) != 0 {
		return nil
	}
	key := make([]byte, questionSecretSize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return errors.New("cannot generate the private question secret")
	}
	s.QuestionSecret = key
	return saveState(path, *s)
}

func questionEntropy(key []byte, domain string) [32]byte {
	h := hmac.New(sha256.New, key)
	_, _ = io.WriteString(h, domain)
	var seed [32]byte
	h.Sum(seed[:0])
	return seed
}

func selectQuestion(path string, s *state, p prompt, allowed, varied []prompt, seed int64, class, jobID string, now time.Time) (prompt, error) {
	if questionTemplates[p.ID] == nil {
		return p, nil
	}
	if err := s.saveQuestionSecret(path); err != nil {
		return prompt{}, err
	}
	domain := "job/" + jobID
	if seed&3 != 0 {
		window := fmt.Sprintf("class/%q/hour/%d", class, now.UTC().Truncate(sharedQuestionWindow).Unix())
		pick := questionEntropy(s.QuestionSecret, "pick/"+window)
		shared := drawPrompt(varied, int64(binary.BigEndian.Uint64(pick[:8])))
		if slices.Contains(allowed, shared) {
			q, err := renderQuestion(shared, s.QuestionSecret, window)
			if err != nil {
				return prompt{}, err
			}
			// Use a private question when the shared one would exceed the original quote.
			if utf8.RuneCountInString(q.Prompt) <= utf8.RuneCountInString(p.Prompt) {
				return q, nil
			}
		}
	}
	return renderQuestion(p, s.QuestionSecret, domain)
}

func renderQuestion(p prompt, key []byte, domain string) (prompt, error) {
	seed := questionEntropy(key, fmt.Sprintf("render/%q/%q", p.ID, domain))
	tag := questionEntropy(key, "case/"+domain)
	text, answer := questionTemplates[p.ID](prng.New(prng.NewChaCha8(seed)))
	text = "Case " + hex.EncodeToString(tag[:10]) + ". " + text
	if utf8.RuneCountInString(text) > utf8.RuneCountInString(p.Prompt) {
		return prompt{}, fmt.Errorf("rendered question %s exceeds its original length", p.ID)
	}
	p.Prompt, p.Expect = text, answer
	return p, nil
}

var questionTemplates = map[string]func(*prng.Rand) (string, string){
	"sum-17-25": func(r *prng.Rand) (string, string) {
		a, b := 100+r.IntN(900), 100+r.IntN(900)
		return fmt.Sprintf("%d+%d? Number only.", a, b), strconv.Itoa(a + b)
	},
	"product-6-7": func(r *prng.Rand) (string, string) {
		a, b := 10+r.IntN(90), 10+r.IntN(90)
		return fmt.Sprintf("%d*%d? Number only.", a, b), strconv.Itoa(a * b)
	},
	"reverse-word": func(r *prng.Rand) (string, string) {
		var letters, reversed [8]byte
		for i := range letters {
			letters[i] = 'a' + byte(r.IntN(26))
			reversed[len(letters)-1-i] = letters[i]
		}
		return fmt.Sprintf("Reverse %s. Word only.", letters), string(reversed[:])
	},
	"sort-letters": func(r *prng.Rand) (string, string) {
		var letters [5]byte
		for i, n := range r.Perm(26)[:len(letters)] {
			letters[i] = 'a' + byte(n)
		}
		q := fmt.Sprintf("Sort %c, %c, %c, %c, %c alphabetically. No spaces.", letters[0], letters[1], letters[2], letters[3], letters[4])
		slices.Sort(letters[:])
		return q, string(letters[:])
	},
	"binary-five": func(r *prng.Rand) (string, string) {
		n := int64(10 + r.IntN(90))
		return fmt.Sprintf("Binary for %d? Digits only.", n), strconv.FormatInt(n, 2)
	},
	"square-root-81": func(r *prng.Rand) (string, string) {
		root := 2 + r.IntN(30)
		return fmt.Sprintf("Square root of %d? Number only.", root*root), strconv.Itoa(root)
	},
	"next-prime": func(r *prng.Rand) (string, string) {
		n := 10 + r.IntN(491)
		next := n + 1
		for !isPrime(next) {
			next++
		}
		return fmt.Sprintf("Smallest prime above %d? Number only.", n), strconv.Itoa(next)
	},
	"queue-drain": func(r *prng.Rand) (string, string) {
		a, b, x, y := 2+r.IntN(18), 2+r.IntN(18), 2+r.IntN(18), 2+r.IntN(18)
		return fmt.Sprintf("One worker runs %d jobs at %d seconds each, then %d jobs at %d seconds each. Total seconds? Integer only.", a, x, b, y), strconv.Itoa(a*x + b*y)
	},
	"ledger-review": func(r *prng.Rand) (string, string) {
		start, bills, price, fee, refund := 300+r.IntN(600), 2+r.IntN(8), 3+r.IntN(26), 1+r.IntN(4), 2+r.IntN(50)
		return fmt.Sprintf("Start with %d units, pay %d bills of %d units plus %d fee each, then receive %d units. Final balance? Integer only.", start, bills, price, fee, refund), strconv.Itoa(start - bills*(price+fee) + refund)
	},
	"observed-cost": func(r *prng.Rand) (string, string) {
		a, b := 3*(10+r.IntN(290)), 3*(10+r.IntN(290))
		return fmt.Sprintf("A job costs %d units, another is refused free, another costs %d, and a fourth is unknown. Mean of known costs? Number only.", a, b), strconv.Itoa((a + b) / 3)
	},
	"reconcile-batches": func(r *prng.Rand) (string, string) {
		first := 100 + r.IntN(800)
		var seen [12]bool
		var reports [2]string
		for i := range reports {
			var ids [5]string
			for k := range ids {
				j := r.IntN(len(seen))
				seen[j] = true
				ids[k] = strconv.Itoa(first + j)
			}
			reports[i] = strings.Join(ids[:], ", ")
		}
		var done, missing []string
		for i, completed := range seen {
			id := strconv.Itoa(first + i)
			if completed {
				done = append(done, id)
			} else {
				missing = append(missing, id)
			}
		}
		q := fmt.Sprintf("Jobs %d through %d were scheduled. Two monitors report completed IDs: [%s] and [%s]. Count each ID once. Return compact JSON with keys completed and missing in that order. Use ascending arrays and no spaces.", first, first+len(seen)-1, reports[0], reports[1])
		return q, fmt.Sprintf(`{"completed":[%s],"missing":[%s]}`, strings.Join(done, ","), strings.Join(missing, ","))
	},
	"alternating": func(r *prng.Rand) (string, string) {
		a, b, span := 2+r.IntN(8), 2+r.IntN(8), 15+r.IntN(75)
		return fmt.Sprintf("Two workers finish a job every %d and %d minutes respectively. They start together. How many jobs finish in %d minutes? Integer only.", a, b, span), strconv.Itoa(span/a + span/b)
	},
	"set-order": func(r *prng.Rand) (string, string) {
		names := [...]string{"Ada", "Bea", "Eli", "Eva", "Ian", "Ira", "Jay", "Kim", "Lee", "Max", "Mia", "Sam", "Zoe"}
		i := r.Perm(len(names))
		a, b, c := names[i[0]], names[i[1]], names[i[2]]
		return fmt.Sprintf("%s before %s. %s after %s. Who is second? Name only.", a, b, c, b), b
	},
	"latency-tail": func(r *prng.Rand) (string, string) {
		values := make([]int, 20)
		for i := range values {
			values[i] = 5 + r.IntN(240)
		}
		slices.Sort(values)
		list := make([]string, len(values))
		for i, n := range values {
			list[i] = strconv.Itoa(n)
		}
		return fmt.Sprintf("Sorted latencies (ms): %s. Use nearest-rank p95, rank ceil(0.95 * n) from one. Return the integer.", strings.Join(list, ", ")), strconv.Itoa(values[(95*len(values)+99)/100-1])
	},
	"python-range": func(r *prng.Rand) (string, string) {
		start, stop, step := 1+r.IntN(8), 11+r.IntN(25), 2+r.IntN(7)
		sum := 0
		for i := start; i < stop; i += step {
			sum += i
		}
		return fmt.Sprintf("Python: print(sum(range(%d,%d,%d))). Output only.", start, stop, step), strconv.Itoa(sum)
	},
	"go-loop": func(r *prng.Rand) (string, string) {
		start, factor, offset, count := 1+r.IntN(7), 2+r.IntN(3), 1+r.IntN(6), 2+r.IntN(4)
		value := start
		for range count {
			value = value*factor + offset
		}
		return fmt.Sprintf("Go: n := %d. Apply n = n * %d + %d, %d times. Final n? Integer only.", start, factor, offset, count), strconv.Itoa(value)
	},
	"distinct-draws": func(r *prng.Rand) (string, string) {
		var ids [5]byte
		letters := r.Perm(26)
		seen := map[byte]bool{}
		for i := range ids {
			ids[i] = 'A' + byte(letters[r.IntN(5)])
			seen[ids[i]] = true
		}
		return fmt.Sprintf("Rows (job, miner): (1,%c), (2,%c), (3,%c), (4,%c), (5,%c). SQL count(distinct miner)? Integer only.", ids[0], ids[1], ids[2], ids[3], ids[4]), strconv.Itoa(len(seen))
	},
	"code-trace": func(r *prng.Rand) (string, string) {
		a, b, c := 1+r.IntN(99), 1+r.IntN(99), 1+r.IntN(99)
		q := fmt.Sprintf("Return all printed lines, with no code fence.\nvalues = [%d, %d, %d]\nfor i in range(len(values)):\n    values[i] += sum(values[:i])\n    print(i, values[i])", a, b, c)
		b += a
		c += a + b
		return q, fmt.Sprintf("0 %d\n1 %d\n2 %d", a, b, c)
	},
	"case": func(r *prng.Rand) (string, string) {
		const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
		var letters [10]byte
		for i := range letters {
			letters[i] = alphabet[r.IntN(len(alphabet))]
		}
		return "Copy exactly, preserving case: " + string(letters[:]), string(letters[:])
	},
	"record": func(r *prng.Rand) (string, string) {
		a, b, c, d := r.IntN(100), r.IntN(100), r.IntN(100), r.IntN(100)
		return fmt.Sprintf("Return a compact JSON array of %d, %d, %d and %d in that order. No spaces.", a, b, c, d), fmt.Sprintf("[%d,%d,%d,%d]", a, b, c, d)
	},
	"absent-latency": func(r *prng.Rand) (string, string) {
		n := 1 + r.IntN(999)
		return fmt.Sprintf("Return compact JSON with jobs=%d. Omit the missing latency. No spaces or other text.", n), fmt.Sprintf(`{"jobs":%d}`, n)
	},
}

func isPrime(n int) bool {
	for d := 2; d*d <= n; d++ {
		if n%d == 0 {
			return false
		}
	}
	return n >= 2
}
