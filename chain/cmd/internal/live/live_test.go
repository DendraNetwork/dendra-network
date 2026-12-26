package live

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	testJob   = "job-0001"
	testMiner = "dendra1miner"
)

var (
	testKey = bytes.Repeat([]byte{0x11}, 32)
	testRun = [RunSize]byte(bytes.Repeat([]byte{0x22}, RunSize))
)

func testSealer(t testing.TB, run byte) *Sealer {
	t.Helper()
	s, err := newSealer(testKey, testJob, testMiner, [RunSize]byte(bytes.Repeat([]byte{run}, RunSize)))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testOpener(t testing.TB) *Opener {
	t.Helper()
	o, err := NewOpener(testKey, testJob, testMiner)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func text(t testing.TB, s *Sealer, words string) []byte {
	t.Helper()
	frame, rest, err := s.Text(words)
	if err != nil || rest != "" {
		t.Fatalf("Text(%q): rest %q, %v", words, rest, err)
	}
	return frame
}

// sealRaw seals any plaintext, right or wrong, the way a miner with the key could.
func sealRaw(t testing.TB, seq uint32, plain []byte) []byte {
	t.Helper()
	k, err := newRunSeal(testKey, bind(labelPiece, testJob, testMiner), testRun)
	if err != nil {
		t.Fatal(err)
	}
	return k.seal(seq, plain)
}

func TestVector(t *testing.T) {
	token := Token(testKey, testJob, testMiner)
	if want := "fc22eab6081dadeb1feb594cdd0ef43636336d7c510b9478b6bf480d7adfd2f3"; token != want {
		t.Errorf("token = %s, want %s", token, want)
	}
	hash, ok := TokenHash(token)
	if want := "6299986eeeab29ea82ea14ca0bce327983b3d3dbdee500258c3d788c1b77f487"; !ok || hash != want {
		t.Errorf("token hash = %s (%t), want %s", hash, ok, want)
	}
	frame := text(t, testSealer(t, 0x22), "Hello")
	sum := sha256.Sum256(frame)
	if got, want := hex.EncodeToString(sum[:]), "ceb8dfa43f61caebab00c0dcf0380669f7f4114c9004307881e7e8892eaf4bdb"; len(frame) != MinFrame || got != want {
		t.Errorf("frame of %d bytes, sha256 %s, want %d and %s", len(frame), got, MinFrame, want)
	}
	piece, err := testOpener(t).Open(frame)
	if err != nil || piece.Kind != KindText || string(piece.Payload) != "Hello" || piece.Restart {
		t.Fatalf("opened %+v, %v", piece, err)
	}
}

func TestTokenHashRefusesWhatIsNotAToken(t *testing.T) {
	good := Token(testKey, testJob, testMiner)
	for _, bad := range []string{"", good[:62], good + "00", strings.ToUpper(good), "zz" + good[2:]} {
		if hash, ok := TokenHash(bad); ok || hash != "" {
			t.Errorf("TokenHash(%q) = %q, %t", bad, hash, ok)
		}
	}
}

func TestOpenRefusals(t *testing.T) {
	sealer := testSealer(t, 0x22)
	first, second := text(t, sealer, "Hello"), text(t, sealer, " world")
	change := func(frame []byte, at int, bit byte) []byte {
		out := bytes.Clone(frame)
		out[at] ^= bit
		return out
	}
	other := func(key []byte, job, miner string) *Opener {
		o, err := NewOpener(key, job, miner)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	for name, c := range map[string]struct {
		opener *Opener
		frame  []byte
		want   error
	}{
		"other key":       {other(bytes.Repeat([]byte{0x12}, 32), testJob, testMiner), first, ErrSeal},
		"other job":       {other(testKey, "job-0002", testMiner), first, ErrSeal},
		"other miner":     {other(testKey, testJob, "dendra1other"), first, ErrSeal},
		"changed run":     {testOpener(t), change(first, 1, 1), ErrSeal},
		"changed seq":     {testOpener(t), change(second, headerSize-1, 1), ErrSeal},
		"gap":             {testOpener(t), second, ErrOrder},
		"flipped bit":     {testOpener(t), change(first, headerSize+3, 0x80), ErrSeal},
		"flipped tag bit": {testOpener(t), change(first, len(first)-1, 1), ErrSeal},
		"other version":   {testOpener(t), change(first, 0, 3), ErrFrame},
		"cut frame":       {testOpener(t), first[:len(first)-1], ErrFrame},
		"cut to a header": {testOpener(t), first[:headerSize], ErrFrame},
		"empty frame":     {testOpener(t), nil, ErrFrame},
		"too long":        {testOpener(t), append([]byte{1}, make([]byte, MaxFrame+pieceBlock-1)...), ErrFrame},
	} {
		if piece, err := c.opener.Open(c.frame); !errors.Is(err, c.want) {
			t.Errorf("%s: opened %+v, error %v, want %v", name, piece, err, c.want)
		}
	}
}

// A wrong sequence already fails through the nonce, so only this test sees it leave the associated data.
func TestTheSequenceAndTheRunAreInTheAssociatedData(t *testing.T) {
	k, err := newRunSeal(testKey, bind(labelPiece, testJob, testMiner), testRun)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte("dendra/answer-piece/v1\x00job-0001\x00dendra1miner\x00"), testRun[:]...)
	want = append(want, 0, 0, 1, 2)
	nonce, aad := k.names(0x0102)
	if !bytes.Equal(aad, want) {
		t.Errorf("associated data = %x, want %x", aad, want)
	}
	if !bytes.Equal(nonce, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2}) {
		t.Errorf("nonce = %x", nonce)
	}
}

func TestReplayedAndSkippedPieces(t *testing.T) {
	sealer, opener := testSealer(t, 0x22), testOpener(t)
	frames := [][]byte{text(t, sealer, "a"), text(t, sealer, "b"), text(t, sealer, "c")}
	for i, step := range []struct {
		frame []byte
		want  error
	}{{frames[0], nil}, {frames[0], ErrOrder}, {frames[2], ErrOrder}, {frames[1], nil}, {frames[2], nil}} {
		if _, err := opener.Open(step.frame); !errors.Is(err, step.want) {
			t.Errorf("step %d: %v, want %v", i, err, step.want)
		}
	}
	if run, next := opener.Position(); run != strings.Repeat("22", RunSize) || next != 3 {
		t.Errorf("position %s %d", run, next)
	}
}

func TestPlaintextRefusals(t *testing.T) {
	padded := func(size int, head ...byte) []byte { return append(head, make([]byte, size-len(head))...) }
	dirty := padded(256, KindText, 0, 1, 'a')
	dirty[255] = 1
	for name, plain := range map[string][]byte{
		"non-zero padding":      dirty,
		"longer than needed":    padded(512, KindText, 0, 1, 'a'),
		"length past the end":   padded(256, KindText, 1, 0, 'a'),
		"cut inside a char":     padded(256, KindText, 0, 1, 0xc3),
		"starts inside a char":  padded(256, KindText, 0, 1, 0xa9),
		"empty text":            padded(256, KindText, 0, 0),
		"status without a byte": padded(256, KindStatus, 0, 0),
		"unknown status":        padded(256, KindStatus, 0, 1, 4),
		"status after writing":  padded(256, KindStatus, 0, 1, 5),
		"status zero":           padded(256, KindStatus, 0, 1, 0),
		"status of two bytes":   padded(256, KindStatus, 0, 2, 1, 1),
		"short end":             padded(256, KindEnd, 0, 4),
		"end of another text":   padded(256, KindEnd, 0, 36),
		"abandoned with words":  padded(256, KindAbandoned, 0, 1, 'a'),
	} {
		if piece, err := testOpener(t).Open(sealRaw(t, 0, plain)); !errors.Is(err, ErrPiece) {
			t.Errorf("%s: opened %+v, error %v", name, piece, err)
		}
	}
}

func TestAnUnknownKindIsCountedAndGivenAsItIs(t *testing.T) {
	opener := testOpener(t)
	for i, kind := range []byte{0, KindSearch + 1, 9, 255} {
		piece, err := opener.Open(sealRaw(t, uint32(i), append([]byte{kind, 0, 2, 7, 7}, make([]byte, 251)...)))
		if err != nil || piece.Kind != kind {
			t.Fatalf("kind %d: %+v, %v", kind, piece, err)
		}
		if query, count := piece.Search(); query != "" || count != 0 {
			t.Errorf("kind %d is read as a search: %q, %d", kind, query, count)
		}
		if _, next := opener.Position(); next != uint32(i)+1 {
			t.Fatalf("an unknown kind left the order at %d", next)
		}
	}
}

func TestTheTwoPhasesOfASearch(t *testing.T) {
	sealer, opener := testSealer(t, 0x22), testOpener(t)
	open := func(frame []byte, err error) Piece {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		piece, err := opener.Open(frame)
		if err != nil {
			t.Fatal(err)
		}
		return piece
	}
	long := strings.Repeat("\U00020000", MaxQueryRunes)
	for _, want := range []string{"rate of the euro", "caf\u00e9 \u6771\u4eac", long} {
		piece := open(sealer.Searching(want))
		if query, count := piece.Search(); piece.Kind != KindSearch || query != want || count != 0 {
			t.Errorf("%q is read as %q, %d", want, query, count)
		}
	}
	for want := 1; want <= MaxResults; want++ {
		piece := open(sealer.Reading(want))
		if query, count := piece.Search(); piece.Kind != KindSearch || query != "" || count != want {
			t.Errorf("%d results are read as %q, %d", want, query, count)
		}
	}
	// The words that follow belong to the same run, and its end covers them alone.
	open(text(t, sealer, "It is 1.08."), nil)
	if piece := open(sealer.End()); piece.Kind != KindEnd {
		t.Fatalf("%+v", piece)
	}
}

func TestASearchPieceThatSaysNothingUsefulIsRefused(t *testing.T) {
	sealer := testSealer(t, 0x22)
	piece := func(payload string) []byte {
		return padPiece(KindSearch, []byte(payload))
	}
	for name, plain := range map[string][]byte{
		"empty":                   piece(""),
		"no phase":                piece("\x00x"),
		"unknown phase":           piece("\x03x"),
		"no query":                piece("\x01"),
		"query too long":          piece("\x01" + strings.Repeat("a", MaxQueryRunes+1)),
		"query of two lines":      piece("\x01a\nb"),
		"query with a line mark":  piece("\x01a\u2028b"),
		"query with a control":    piece("\x01a\u009bb"),
		"query in broken UTF-8":   piece("\x01a\xff"),
		"no count":                piece("\x02"),
		"no result":               piece("\x02\x00"),
		"more results than sent":  piece("\x02\x06"),
		"a count of two bytes":    piece("\x02\x01\x01"),
		"a count written in text": piece("\x023"),
	} {
		if got, err := testOpener(t).Open(sealRaw(t, 0, plain)); !errors.Is(err, ErrPiece) {
			t.Errorf("%s: opened %+v, error %v", name, got, err)
		}
	}
	for name, seal := range map[string]func() ([]byte, error){
		"empty query":    func() ([]byte, error) { return sealer.Searching("") },
		"long query":     func() ([]byte, error) { return sealer.Searching(strings.Repeat("a", MaxQueryRunes+1)) },
		"two lines":      func() ([]byte, error) { return sealer.Searching("a\nb") },
		"no result":      func() ([]byte, error) { return sealer.Reading(0) },
		"too many":       func() ([]byte, error) { return sealer.Reading(MaxResults + 1) },
		"minus 254":      func() ([]byte, error) { return sealer.Reading(-254) },
		"status four":    func() ([]byte, error) { return sealer.Status(4) },
		"status of kind": func() ([]byte, error) { return sealer.Status(KindSearch) },
	} {
		if frame, err := seal(); !errors.Is(err, ErrPiece) || frame != nil {
			t.Errorf("%s was sealed: %v", name, err)
		}
	}
	if frame := text(t, sealer, "x"); !bytes.Equal(frame[1+RunSize:headerSize], make([]byte, 4)) {
		t.Error("a refused piece took a number of the run")
	}
}

func TestAWholeRun(t *testing.T) {
	sealer, opener := testSealer(t, 0x22), testOpener(t)
	words := []string{"naïve, ", "日本 … ", strings.Repeat("ß", 1200)}
	status, err := sealer.Status(StatusWriting)
	if err != nil {
		t.Fatal(err)
	}
	frames := [][]byte{status}
	for _, w := range words {
		frames = append(frames, text(t, sealer, w))
	}
	end, err := sealer.End()
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for i, frame := range append(frames, end) {
		if len(frame) < MinFrame || len(frame) > MaxFrame || (len(frame)-MinFrame)%pieceBlock != 0 {
			t.Errorf("frame %d has %d bytes", i, len(frame))
		}
		piece, err := opener.Open(frame)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if piece.Kind == KindText {
			got.Write(piece.Payload)
		}
	}
	if want := strings.Join(words, ""); got.String() != want {
		t.Fatalf("the joined text has %d bytes, want %d", got.Len(), len(want))
	}
	if _, _, err := sealer.Text("more"); !errors.Is(err, ErrOver) {
		t.Errorf("a sealer went on after its end: %v", err)
	}
	if _, err := opener.Open(sealRaw(t, 5, append([]byte{KindText, 0, 1, 'x'}, make([]byte, 252)...))); !errors.Is(err, ErrOrder) {
		t.Errorf("an opener went on after the end of a run: %v", err)
	}
}

func TestALongTextIsCutBetweenCharacters(t *testing.T) {
	long := "a" + strings.Repeat("€", 3000)
	sealer, opener := testSealer(t, 0x22), testOpener(t)
	var got strings.Builder
	for rest := long; rest != ""; {
		frame, next, err := sealer.Text(rest)
		if err != nil {
			t.Fatal(err)
		}
		piece, err := opener.Open(frame)
		if err != nil {
			t.Fatal(err)
		}
		got.Write(piece.Payload)
		rest = next
	}
	if got.String() != long {
		t.Fatal("the joined text differs")
	}
	if _, _, err := sealer.Text("\xc3"); !errors.Is(err, ErrPiece) {
		t.Errorf("a sealer took broken UTF-8: %v", err)
	}
	if _, _, err := sealer.Text(""); !errors.Is(err, ErrPiece) {
		t.Errorf("a sealer took an empty text: %v", err)
	}
}

func TestANewRunReplacesTheOldOne(t *testing.T) {
	opener := testOpener(t)
	one, two := testSealer(t, 0x22), testSealer(t, 0x33)
	old := [][]byte{text(t, one, "wrong"), text(t, one, " words")}
	if piece, err := opener.Open(old[0]); err != nil || piece.Restart {
		t.Fatalf("%+v, %v", piece, err)
	}
	abandoned, err := one.Abandon()
	if err != nil {
		t.Fatal(err)
	}
	if piece, err := opener.Open(text(t, two, "right")); err != nil || !piece.Restart {
		t.Fatalf("the second run is not announced: %+v, %v", piece, err)
	}
	for name, frame := range map[string][]byte{"next of the old run": old[1], "first of the old run": old[0], "end of the old run": abandoned} {
		if _, err := opener.Open(frame); !errors.Is(err, ErrOrder) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The end covers the words of the second run alone.
	end, err := two.End()
	if err != nil {
		t.Fatal(err)
	}
	if piece, err := opener.Open(end); err != nil || piece.Restart || piece.Kind != KindEnd {
		t.Fatalf("%+v, %v", piece, err)
	}
	three := testSealer(t, 0x44)
	text(t, three, "lost")
	if _, err := opener.Open(text(t, three, "seen")); !errors.Is(err, ErrOrder) {
		t.Errorf("a run opened at its second piece: %v", err)
	}
	for _, run := range []byte{0x55, 0x66} {
		if _, err := opener.Open(text(t, testSealer(t, run), "x")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := opener.Open(text(t, testSealer(t, 0x77), "x")); !errors.Is(err, ErrOrder) {
		t.Errorf("a run past the limit of %d: %v", MaxRuns, err)
	}
}

func TestSealersDrawTheirRunAndStopAtTheLimit(t *testing.T) {
	a, err := NewSealer(testKey, testJob, testMiner)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewSealer(testKey, testJob, testMiner)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(text(t, a, "x")[1:1+RunSize], text(t, b, "x")[1:1+RunSize]) {
		t.Fatal("two sealers share a run, so a nonce is used twice under one key")
	}
	for i := 1; i < MaxPieces; i++ {
		text(t, a, "x")
	}
	if _, _, err := a.Text("x"); !errors.Is(err, ErrOver) {
		t.Fatalf("piece %d: %v", MaxPieces+1, err)
	}
	for name, build := range map[string]func() error{
		"short key":        func() error { _, err := NewSealer(testKey[:31], testJob, testMiner); return err },
		"no job":           func() error { _, err := NewSealer(testKey, "", testMiner); return err },
		"no miner":         func() error { _, err := NewOpener(testKey, testJob, ""); return err },
		"zero byte in job": func() error { _, err := NewOpener(testKey, "a\x00b", testMiner); return err },
	} {
		if build() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestParseFrameReadsTheClearPart(t *testing.T) {
	sealer := testSealer(t, 0x22)
	text(t, sealer, "a")
	run, seq, err := ParseFrame(text(t, sealer, "b"))
	if err != nil || run != testRun || seq != 1 {
		t.Fatalf("%x %d %v", run, seq, err)
	}
}

func TestWaitSeconds(t *testing.T) {
	for _, c := range []struct {
		lines []string
		want  int
	}{
		{nil, 0}, {[]string{""}, 0}, {[]string{"wait=3"}, 3}, {[]string{"wait=20"}, 20}, {[]string{"wait=21"}, 0},
		{[]string{"wait=0"}, 0}, {[]string{"wait=-1"}, 0}, {[]string{"wait=+3"}, 0}, {[]string{"wait"}, 0},
		{[]string{"respond-async, Wait = 7; foo"}, 7}, {[]string{"respond-async", "wait=8"}, 8},
		{[]string{"wait=4, wait=9"}, 4}, {[]string{"wait=99999999999999999999"}, 0}, {[]string{"await=3"}, 0},
	} {
		if got := WaitSeconds(c.lines); got != c.want {
			t.Errorf("WaitSeconds(%q) = %d, want %d", c.lines, got, c.want)
		}
	}
	if got := WaitSeconds([]string{Wait(8)}); got != 8 {
		t.Errorf("Wait(8) is read back as %d", got)
	}
}

// FuzzOpen gives the opener both raw frames and well sealed plaintexts of any content. What it
// accepts must be the one way to write that piece.
func FuzzOpen(f *testing.F) {
	f.Add(text(f, testSealer(f, 0x22), "Hello"), false)
	f.Add(append([]byte{KindText, 0, 5, 'H', 'e', 'l', 'l', 'o'}, make([]byte, 248)...), true)
	f.Add(append([]byte{KindText, 1, 0}, append(bytes.Repeat([]byte("a"), 256), make([]byte, 253)...)...), true)
	f.Add(append([]byte{KindStatus, 0, 1, 2}, make([]byte, 252)...), true)
	f.Add(append([]byte{KindAbandoned, 0, 0}, make([]byte, 253)...), true)
	f.Add(append([]byte{KindSearch, 0, 5, PhaseSearching, 'e', 'u', 'r', 'o'}, make([]byte, 248)...), true)
	f.Add(append([]byte{KindSearch, 0, 2, PhaseReading, 5}, make([]byte, 251)...), true)
	f.Fuzz(func(t *testing.T, data []byte, sealed bool) {
		frame := data
		if sealed {
			frame = sealRaw(t, 0, data)
		}
		opener := testOpener(t)
		piece, err := opener.Open(frame)
		if err != nil {
			if run, next := opener.Position(); run != "" || next != 0 {
				t.Fatalf("a refused frame moved the order to %q %d", run, next)
			}
			return
		}
		if len(piece.Payload) > MaxPayload || (piece.Kind == KindText && !utf8.Valid(piece.Payload)) {
			t.Fatalf("accepted %d bytes of kind %d", len(piece.Payload), piece.Kind)
		}
		query, count := piece.Search()
		if (piece.Kind == KindSearch) != (query != "" || count != 0) || !utf8.ValidString(query) || strings.ContainsAny(query, "\n\r\x00\x1b") || count > MaxResults {
			t.Fatalf("kind %d is read as a search for %q, %d results", piece.Kind, query, count)
		}
		if sealed && !bytes.Equal(padPiece(piece.Kind, piece.Payload), data) {
			t.Fatal("two plaintexts carry the same piece")
		}
	})
}
