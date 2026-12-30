package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
)

// The keywords of a modelfile as the engine prints it; the compose script matches the first one as written.
const (
	keywordFrom      = "FROM"
	keywordAdapter   = "ADAPTER"
	keywordTemplate  = "TEMPLATE"
	keywordParameter = "PARAMETER"
)

// The two one-shot services that put the models in the engines' stores (deploy/mainnet-miner/docker-compose.yml):
// model-init, before the miner, and judge-model-init, in the judge profile. Each case extracts the shipped service (its
// entrypoint, its command and its environment, as compose interpolates them) and runs the command under sh against a
// fake engine client (a fake `ollama` on a PATH that holds only the tools of the engine's image) and a fabricated
// store. Nothing is pulled and no container is started.
//
// The pins the shell applies are fabricated here (the decided files are gigabytes): that the shipped pins of model-init
// are the decided weights is app/genesis_mainnet_kit_pins_test.go::TestKitComposePinsTheDecidedWeights; the judge's pin
// is held to the miner's judge model below.

// modelInitImageTools are the tools of the engine's image (ubuntu) the shells may call, besides sh's builtins.
var modelInitImageTools = []string{"sha256sum", "tr", "sleep", "cat", "sed", "grep", "head", "cut", "sort", "mkdir", "mktemp", "mv", "rm"}

// modelInitCompose is the shipped compose file, or DENDRA_KIT_COMPOSE (a mutated copy, for a sabotage).
func modelInitCompose(t *testing.T) map[string]any {
	t.Helper()
	path := os.Getenv("DENDRA_KIT_COMPOSE")
	if path == "" {
		path = filepath.Join(composeRepoRoot(t), "deploy", "mainnet-miner", "docker-compose.yml")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s does not parse: %v", path, err)
	}
	return doc
}

func modelInitService(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	services, _ := doc["services"].(map[string]any)
	svc, _ := services[name].(map[string]any)
	if svc == nil {
		t.Fatalf("the compose file has no service %s", name)
	}
	return svc
}

var composeVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

// composeInterpolate is compose's interpolation of one value: $$ is a dollar sign; ${NAME}, ${NAME:-default},
// ${NAME-default}, ${NAME:?message}, ${NAME?message} and $NAME read vars. With vars nil, any variable is an error: a
// command reads its values through the service's environment, never through compose. A form the bench does not know
// (a nested variable, a lone dollar sign) is an error too, not a guess.
func composeInterpolate(s string, vars map[string]string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == '$' {
			b.WriteByte('$')
			i++
			continue
		}
		at := s[i:min(len(s), i+40)]
		if vars == nil {
			return "", fmt.Errorf("a compose variable at %q: the command reads none, its values come through environment", at)
		}
		if i+1 < len(s) && s[i+1] == '{' {
			end := strings.IndexByte(s[i:], '}')
			if end < 0 {
				return "", fmt.Errorf("an unclosed variable at %q", at)
			}
			body := s[i+2 : i+end]
			name := composeVarName.FindString(body)
			op := body[len(name):]
			if name == "" || strings.ContainsAny(op, "${") {
				return "", fmt.Errorf("a variable form the bench does not know at %q", at)
			}
			val, set := vars[name]
			switch {
			case op == "":
			case strings.HasPrefix(op, ":-"):
				if val == "" {
					val = op[2:]
				}
			case strings.HasPrefix(op, "-"):
				if !set {
					val = op[1:]
				}
			case strings.HasPrefix(op, ":?"):
				if val == "" {
					return "", fmt.Errorf("compose refuses: %s %s", name, op[2:])
				}
			case strings.HasPrefix(op, "?"):
				if !set {
					return "", fmt.Errorf("compose refuses: %s %s", name, op[1:])
				}
			default:
				return "", fmt.Errorf("a variable form the bench does not know at %q", at)
			}
			b.WriteString(val)
			i += end
			continue
		}
		name := composeVarName.FindString(s[i+1:])
		if name == "" {
			return "", fmt.Errorf("a lone dollar sign at %q", at)
		}
		b.WriteString(vars[name])
		i += len(name)
	}
	return b.String(), nil
}

// modelInitShell is the shell the service runs: its entrypoint is sh -c, its command one string, with no compose
// variable in it.
func modelInitShell(t *testing.T, svc map[string]any) string {
	t.Helper()
	ep, _ := svc["entrypoint"].([]any)
	if len(ep) != 2 || ep[0] != "/bin/sh" || ep[1] != "-c" {
		t.Fatalf("the entrypoint is %v, not [/bin/sh -c]", svc["entrypoint"])
	}
	cmd, _ := svc["command"].([]any)
	if len(cmd) != 1 {
		t.Fatalf("the command is %d strings, not one", len(cmd))
	}
	s, _ := cmd[0].(string)
	out, err := composeInterpolate(s, nil)
	if err != nil {
		t.Fatalf("the command: %v", err)
	}
	return out
}

// modelInitEnv is the environment compose gives the service from the .env values dotenv.
func modelInitEnv(svc map[string]any, dotenv map[string]string) (map[string]string, error) {
	raw, ok := svc["environment"].(map[string]any)
	if !ok {
		return nil, errors.New("the environment is not written as a map")
	}
	env := map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s is not a string (%v)", k, v)
		}
		out, err := composeInterpolate(s, dotenv)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", k, err)
		}
		env[k] = out
	}
	return env, nil
}

// modelInitFakeOllama is the fake engine client. A pull copies the layers that lib/<tag> lists (kind, sha256 the
// blob is named by, its content file) into the store, records the model in eng/<tag> and writes its manifest where the
// engine keeps it (models/manifests/registry.ollama.ai/<namespace>/<name>/<tag>, every digest of the record); show
// --modelfile writes a `FROM` line for the model and for its projector, in that order, and an `ADAPTER` line for an
// adapter, as the engine does; cp copies a record and writes the copy's manifest. fail-pull-<tag> makes a pull fail,
// cp-wrong is the record a copy writes instead of its source. Every call is written to calls.
const modelInitFakeOllama = `#!@SH@
W="$FAKE_WORLD"
san() { printf '%s' "$1" | @TR@ '/:' '__'; }
writeman() {
  n="$1"; ns=library; tg=latest
  case "$n" in */*) ns="${n%%/*}"; n="${n#*/}" ;; esac
  case "$n" in *:*) tg="${n#*:}"; n="${n%%:*}" ;; esac
  d="$FAKE_STORE/models/manifests/registry.ollama.ai/$ns/$n"
  @MKDIR@ -p "$d"
  { printf '{"schemaVersion":2,"layers":['; while read -r kind sum; do printf '{"mediaType":"application/vnd.ollama.image.%s","digest":"sha256:%s"},' "$kind" "$sum"; done < "$2"; printf ']}'; } > "$d/$tg"
}
printf '%s\n' "$*" >> "$W/calls"
case "$1" in
list) exit 0 ;;
pull)
  n=$(san "$2")
  [ ! -e "$W/fail-pull-$n" ] || { echo "pulling manifest: network unreachable" >&2; exit 1; }
  [ -f "$W/lib/$n" ] || { echo "pull model manifest: file does not exist" >&2; exit 1; }
  @MKDIR@ -p "$FAKE_STORE/models/blobs" "$W/eng"
  : > "$W/eng/$n.part"
  while read -r kind sum src; do
    @CP@ "$src" "$FAKE_STORE/models/blobs/sha256-$sum"
    printf '%s %s\n' "$kind" "$sum" >> "$W/eng/$n.part"
  done < "$W/lib/$n"
  @MV@ "$W/eng/$n.part" "$W/eng/$n"
  writeman "$2" "$W/eng/$n"
  echo success ;;
show)
  [ "$2" = --modelfile ] || exit 2
  n=$(san "$3")
  [ -f "$W/eng/$n" ] || { echo "Error: model '$3' not found" >&2; exit 1; }
  printf '# Modelfile generated by "ollama show"\n# To build a new Modelfile based on this, replace from with:\n# from %s\n\n' "$3"
  while read -r kind sum; do
    case "$kind" in
    model|projector) printf '` + keywordFrom + ` /ollama/.ollama/models/blobs/sha256-%s\n' "$sum" ;;
    adapter) printf '` + keywordAdapter + ` /ollama/.ollama/models/blobs/sha256-%s\n' "$sum" ;;
    esac
  done < "$W/eng/$n"
  printf '` + keywordTemplate + ` {{ .Prompt }}\n` + keywordParameter + ` stop "<end_of_turn>"\n' ;;
cp)
  s=$(san "$2"); d=$(san "$3")
  [ -f "$W/eng/$s" ] || { echo "Error: model '$2' not found" >&2; exit 1; }
  if [ -f "$W/cp-wrong" ]; then @CP@ "$W/cp-wrong" "$W/eng/$d"; else @CP@ "$W/eng/$s" "$W/eng/$d"; fi
  writeman "$3" "$W/eng/$d"
  echo "copied '$2' to '$3'" ;;
*) echo "the fake engine client does not know $1" >&2; exit 2 ;;
esac
`

// The source transport is faked at the model-fetch boundary. The original fixture still controls
// the files seen by ollama show and ollama cp, including damaged bytes and a moved tag.
const modelInitFakeFetch = `#!@SH@
[ "$1" = model-fetch ] && [ "$2" = "$FAKE_STORE" ] || exit 2
printf '%s %s\n' "$3" "$5" >> "$FAKE_WORLD/index-pins"
exec ollama pull "$3"
`

// modelInitWorld is one fabricated machine: the store, the fake engine's world and the PATH of the image.
type modelInitWorld struct {
	t                 *testing.T
	sh, store, world  string
	bin, meminfo, dir string
}

func newModelInitWorld(t *testing.T) *modelInitWorld {
	t.Helper()
	w := &modelInitWorld{t: t, dir: t.TempDir()}
	w.store, w.world, w.bin = filepath.Join(w.dir, "store"), filepath.Join(w.dir, "world"), filepath.Join(w.dir, "bin")
	w.meminfo = filepath.Join(w.dir, "meminfo")
	for _, d := range []string{w.store, filepath.Join(w.world, "lib"), filepath.Join(w.world, "src"), w.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	look := func(tool string) string {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not available: the shells of the init services are not run", tool)
		}
		return p
	}
	w.sh = look("sh")
	for _, tool := range modelInitImageTools {
		if err := os.Symlink(look(tool), filepath.Join(w.bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	fake := strings.NewReplacer("@SH@", w.sh, "@TR@", look("tr"), "@MKDIR@", look("mkdir"), "@CP@", look("cp"), "@MV@", look("mv")).
		Replace(modelInitFakeOllama)
	if err := os.WriteFile(filepath.Join(w.bin, "ollama"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	return w
}

// blob is a content file of the world and its sha256.
func (w *modelInitWorld) blob(content string) (string, string) {
	sum := sha256.Sum256([]byte(content))
	h := hex.EncodeToString(sum[:])
	p := filepath.Join(w.world, "src", h)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
	return h, p
}

func modelInitSan(name string) string { return strings.NewReplacer("/", "_", ":", "_").Replace(name) }

// lib makes tag pullable: a config, its model layer named model and holding the content of src, a projector and a
// template beside it, as the decided tags carry them, and one layer of each extra kind (adapter, params...). It answers
// every digest of the tag's manifest.
func (w *modelInitWorld) lib(tag, model, src string, extra ...string) []string {
	cfg, cfgSrc := w.blob("config of " + tag)
	pj, pjSrc := w.blob("projector of " + tag)
	tp, tpSrc := w.blob("template of " + tag)
	body := fmt.Sprintf("config %s %s\nmodel %s %s\nprojector %s %s\ntemplate %s %s\n", cfg, cfgSrc, model, src, pj, pjSrc, tp, tpSrc)
	set := []string{cfg, model, pj, tp}
	for _, kind := range extra {
		h, s := w.blob(kind + " added to " + tag)
		body += fmt.Sprintf("%s %s %s\n", kind, h, s)
		set = append(set, h)
	}
	if err := os.WriteFile(filepath.Join(w.world, "lib", modelInitSan(tag)), []byte(body), 0o644); err != nil {
		w.t.Fatal(err)
	}
	return set
}

// decided is the manifest lib writes for tag on the model layer model, without extra layers: the pin of a case.
func (w *modelInitWorld) decided(tag, model string) string {
	cfg, _ := w.blob("config of " + tag)
	pj, _ := w.blob("projector of " + tag)
	tp, _ := w.blob("template of " + tag)
	return strings.Join([]string{cfg, model, pj, tp}, " ")
}

func (w *modelInitWorld) flag(name, body string) {
	if err := os.WriteFile(filepath.Join(w.world, name), []byte(body), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// engineModel is the model layer the fake engine holds for name ("" when it holds none).
func (w *modelInitWorld) engineModel(name string) string {
	b, err := os.ReadFile(filepath.Join(w.world, "eng", modelInitSan(name)))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "model" {
			return f[1]
		}
	}
	return ""
}

func (w *modelInitWorld) calls() []string {
	b, _ := os.ReadFile(filepath.Join(w.world, "calls"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (w *modelInitWorld) called(call string) bool {
	for _, c := range w.calls() {
		if c == call {
			return true
		}
	}
	return false
}

func (w *modelInitWorld) calledVerb(verb string) bool {
	for _, c := range w.calls() {
		if strings.HasPrefix(c, verb+" ") {
			return true
		}
	}
	return false
}

// run runs script with env, the world's PATH and the fake engine's variables; it returns what the shell wrote and its
// exit status.
func (w *modelInitWorld) run(script string, env map[string]string) (string, int) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.sh, "-c", script)
	cmd.Dir = w.dir
	cmd.Env = []string{"TMPDIR=" + w.dir, "PATH=" + w.bin, "FAKE_WORLD=" + w.world, "FAKE_STORE=" + w.store, "LC_ALL=C"}
	fakeFetch := filepath.Join(w.bin, "model-fetch")
	if err := os.WriteFile(fakeFetch, []byte(strings.ReplaceAll(modelInitFakeFetch, "@SH@", w.sh)), 0o700); err != nil {
		w.t.Fatal(err)
	}
	for k, v := range env {
		if k == "DENDRA_MODEL_FETCH" && v == "/model-tools/dendra-miner" {
			v = fakeFetch
		}
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		code = ee.ExitCode()
	case err != nil:
		w.t.Fatalf("the shell did not run: %v", err)
	}
	if ctx.Err() != nil {
		w.t.Fatalf("the shell did not end in 30 s: %s", out)
	}
	return string(out), code
}

// modelInitVolumes is the volumes of a service as written (short form).
func modelInitVolumes(svc map[string]any) []string {
	var out []string
	vs, _ := svc["volumes"].([]any)
	for _, v := range vs {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func modelInitDependsOn(svc map[string]any) []string {
	var out []string
	switch d := svc["depends_on"].(type) {
	case []any:
		for _, v := range d {
			out = append(out, fmt.Sprint(v))
		}
	case map[string]any:
		for k := range d {
			out = append(out, k)
		}
	}
	return out
}

func modelInitHas(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// modelInitDotenv is the .env install.sh writes for a miner of network on model id.
func modelInitDotenv(network, id string) map[string]string {
	return map[string]string{"DENDRA_NETWORK": network, "DENDRA_MODEL_ID": id}
}

// The service model-init as compose runs it: before the miner (which waits for its success), on the work engine, with
// the engine's store mounted read-only where its shell reads it, and the served model's id required.
func TestModelInitServiceShape(t *testing.T) {
	doc := modelInitCompose(t)
	svc := modelInitService(t, doc, "model-init")
	env, err := modelInitEnv(svc, modelInitDotenv("mainnet", "text-8gb"))
	if err != nil {
		t.Fatal(err)
	}
	deps := modelInitDependsOn(svc)
	if len(deps) != 1 {
		t.Fatalf("model-init needs one engine, got %v", deps)
	}
	engine, err := composeInterpolate(deps[0], modelInitDotenv("mainnet", "text-8gb"))
	if err != nil || engine != "ollama" || env["OLLAMA_HOST"] != "http://ollama:11434" {
		t.Fatalf("model-init does not talk to the work engine: OLLAMA_HOST %q, depends_on %v (%v)", env["OLLAMA_HOST"], deps, err)
	}
	if env["DENDRA_NETWORK"] != "mainnet" || env["DENDRA_MODEL_ID"] != "text-8gb" {
		t.Fatalf("the network and the model id do not reach the shell: %q %q", env["DENDRA_NETWORK"], env["DENDRA_MODEL_ID"])
	}
	store := env["DENDRA_ENGINE_STORE"]
	if store == "" || !modelInitHas(modelInitVolumes(svc), "ollama-models:"+store) {
		t.Fatalf("the work engine's store is not mounted at DENDRA_ENGINE_STORE %q: %v", store, modelInitVolumes(svc))
	}
	if _, err := modelInitEnv(svc, map[string]string{"DENDRA_NETWORK": "mainnet"}); err == nil || !strings.Contains(err.Error(), "refuses") {
		t.Fatalf("compose starts model-init without DENDRA_MODEL_ID: %v", err)
	}
	if fmt.Sprint(svc["restart"]) != "no" {
		t.Fatalf("model-init restarts (%v): a one-shot whose failure keeps the miner stopped", svc["restart"])
	}
	miner := modelInitService(t, doc, "miner")
	dep, _ := miner["depends_on"].(map[string]any)
	cond, _ := dep["model-init"].(map[string]any)
	if cond["condition"] != "service_completed_successfully" {
		t.Fatalf("the miner does not wait for model-init's success: %v", miner["depends_on"])
	}
	modelInitShell(t, svc)
}

// TestJudgeModelInitWaitsForModelInit holds the two fetches apart: each checks the disk reserve of
// internal/modelfetch/blob.go::space alone, so run together on one disk they could each pass it and leave the
// local node less than the reserve between them.
func TestJudgeModelInitWaitsForModelInit(t *testing.T) {
	doc := modelInitCompose(t)
	judge := modelInitService(t, doc, "judge-model-init")
	dep, _ := judge["depends_on"].(map[string]any)
	cond, _ := dep["model-init"].(map[string]any)
	if cond["condition"] != "service_completed_successfully" {
		t.Fatalf("judge-model-init does not wait for model-init to end: %v", judge["depends_on"])
	}
	if _, ok := dep["ollama-cpu"]; !ok {
		t.Fatalf("judge-model-init no longer depends on its engine: %v", judge["depends_on"])
	}
}

// modelInitCase is the shipped model-init run on a world, with fabricated pins for text-a and text-b.
type modelInitCase struct {
	w                 *modelInitWorld
	shell             string
	env               map[string]string
	hexA, srcA, tagA  string
	hexE, srcE, embed string
	pins              string
	out               string
	code              int
}

func newModelInitCase(t *testing.T, network, id string) *modelInitCase {
	t.Helper()
	svc := modelInitService(t, modelInitCompose(t), "model-init")
	c := &modelInitCase{w: newModelInitWorld(t), shell: modelInitShell(t, svc), tagA: "ns/model-a:q4", embed: "nomic-embed-text"}
	env, err := modelInitEnv(svc, modelInitDotenv(network, id))
	if err != nil {
		t.Fatal(err)
	}
	c.env = env
	c.env["DENDRA_CARD_CHOICE"] = filepath.Join(c.w.dir, "work-model.pull")
	if err := os.WriteFile(c.env["DENDRA_CARD_CHOICE"], []byte(id+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c.hexA, c.srcA = c.w.blob("the decided weights of text-a")
	hexB, _ := c.w.blob("the decided weights of text-b")
	c.hexE, c.srcE = c.w.blob("the embedder")
	c.pins = fmt.Sprintf("text-a %s %s\ntext-b ns/model-b:q8 %s\n", c.tagA, c.hexA, hexB)
	c.env["DENDRA_MODEL_PINS"] = c.pins
	c.env["DENDRA_MODEL_MANIFESTS"] = c.tagA + " " + c.w.decided(c.tagA, c.hexA) + "\nns/model-b:q8 " + c.w.decided("ns/model-b:q8", hexB) + "\n"
	c.env["DENDRA_ENGINE_STORE"] = c.w.store
	if c.env["DENDRA_EMBED_API_MODEL"] != c.embed || !strings.HasPrefix(c.env["DENDRA_EMBED_PIN"], c.embed+" ") {
		t.Fatalf("the embedder is %q, pinned %q, not %s by default", c.env["DENDRA_EMBED_API_MODEL"], c.env["DENDRA_EMBED_PIN"], c.embed)
	}
	c.env["DENDRA_EMBED_PIN"] = c.embed + " " + c.hexE
	c.env["DENDRA_EMBED_MANIFEST"] = strings.Join(c.w.lib(c.embed, c.hexE, c.srcE), " ")
	return c
}

func (c *modelInitCase) run() {
	c.out, c.code = c.w.run(c.shell, c.env)
	c.w.t.Logf("exit %d, calls %q:\n%s", c.code, c.w.calls(), c.out)
}

func (c *modelInitCase) mustStop(words ...string) {
	t := c.w.t
	t.Helper()
	if c.code == 0 {
		t.Fatalf("model-init succeeded, and the miner would start")
	}
	for _, word := range words {
		if !strings.Contains(c.out, word) {
			t.Fatalf("the output does not say %q", word)
		}
	}
	if !strings.Contains(c.out, "The miner stays stopped.") {
		t.Fatalf("the output does not say that the miner stays stopped")
	}
}

// The decided weights: the tag is pulled, its model layer is the pinned sha256 in the store, the model is copied under
// the registry's id, which then names the same layer, and the embedder is pulled.
func TestModelInitServesTheDecidedWeightsUnderTheID(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.run()
	if c.code != 0 {
		t.Fatalf("model-init failed on the decided weights")
	}
	for _, call := range []string{"pull " + c.tagA, "cp " + c.tagA + " text-a", "pull " + c.embed} {
		if !c.w.called(call) {
			t.Fatalf("no call %q", call)
		}
	}
	if c.w.called("pull text-a") {
		t.Fatal("the neutral id was pulled from the library")
	}
	if got := c.w.engineModel("text-a"); got != c.hexA {
		t.Fatalf("the engine serves text-a with the model layer %q, not the decided %s", got, c.hexA)
	}
}

func TestModelInitRecordsOnlyNewManifests(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	manifests := filepath.Join(c.w.store, "models", "manifests", "registry.ollama.ai")
	receipts := filepath.Join(c.w.store, ".dendra-manifests")
	// The operator already has the source tag. Only the alias is new.
	tag := filepath.Join("ns", "model-a", "q4")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(manifests, tag)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifests, tag), []byte("operator model"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.run()
	if c.code != 0 {
		t.Fatal("model-init failed on the decided weights")
	}
	if _, err := os.Stat(filepath.Join(receipts, tag)); !os.IsNotExist(err) {
		t.Fatalf("the existing tag acquired a receipt: %v", err)
	}
	alias := filepath.Join("library", "text-a", "latest")
	manifest, err := os.ReadFile(filepath.Join(manifests, alias))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(manifest))
	receipt, err := os.ReadFile(filepath.Join(receipts, alias))
	if err != nil || strings.TrimSpace(string(receipt)) != want {
		t.Fatalf("new alias receipt = %q, %v, want %s", receipt, err, want)
	}
	if err := os.WriteFile(filepath.Join(receipts, alias), []byte(strings.Repeat("a", 64)), 0o644); err != nil {
		t.Fatal(err)
	}
	c.run()
	receipt, err = os.ReadFile(filepath.Join(receipts, alias))
	if c.code != 0 || err != nil || string(receipt) != strings.Repeat("a", 64) {
		t.Fatalf("reinstall changed the existing receipt: %q, %v", receipt, err)
	}
}

// The tag now names another file (the publisher moved it): the miner stays stopped, nothing is copied under the id.
func TestModelInitRefusesATagThatMoved(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	other, src := c.w.blob("weights pushed later under the same tag")
	c.w.lib(c.tagA, other, src)
	c.run()
	c.mustStop("not the decided "+c.hexA, other)
	if c.w.calledVerb("cp") || c.w.called("pull "+c.embed) {
		t.Fatalf("model-init went on after the refusal: %q", c.w.calls())
	}
}

// The store holds a file under the decided name whose content is not it: refused as damaged, nothing copied.
func TestModelInitRefusesADamagedLayer(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	_, bad := c.w.blob("one byte of the decided weights changed")
	c.w.lib(c.tagA, c.hexA, bad)
	c.run()
	c.mustStop("damaged", "not the decided "+c.hexA)
	if c.w.calledVerb("cp") {
		t.Fatalf("a damaged layer was copied under the id: %q", c.w.calls())
	}
}

// A pull that fails keeps the miner stopped, at the pull: nothing is read or copied after it.
func TestModelInitStopsOnAFailedPull(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.w.flag("fail-pull-"+modelInitSan(c.tagA), "")
	c.run()
	c.mustStop("the pull of " + c.tagA + " failed")
	if c.w.calledVerb("cp") || c.w.calledVerb("show") {
		t.Fatalf("went on after a failed pull: %q", c.w.calls())
	}
}

// A failed pull exits so Compose can apply its restart limit.
func TestJudgeModelInitStopsOnAFailedPull(t *testing.T) {
	c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
	c.w.lib(c.tag, c.hexJ, c.srcJ)
	c.w.flag("fail-pull-"+modelInitSan(c.tag), "")
	c.run()
	c.mustFail("the pull of "+c.tag+" failed", "The judge has no model")
	if c.w.calledVerb("show") {
		t.Fatalf("went on after a failed pull: %q", c.w.calls())
	}
}

// A copy under the id that names another layer is refused.
func TestModelInitChecksTheIDAfterTheCopy(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	other, _ := c.w.blob("another model")
	c.w.flag("cp-wrong", "model "+other+"\n")
	c.run()
	c.mustStop("after the copy", other)
}

// The embedder's pull failing keeps the miner stopped too.
func TestModelInitStopsOnTheEmbedder(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.w.flag("fail-pull-"+modelInitSan(c.embed), "")
	c.run()
	c.mustStop("the embedder " + c.embed)
}

// On the mainnet, an id without a pin is no work model of the genesis: refused before any pull, the decided ids named.
func TestModelInitRefusesAnUnpinnedIDOnTheMainnet(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "llama3.1:8b-instruct-q4_K_M")
	c.run()
	c.mustStop("llama3.1:8b-instruct-q4_K_M", "text-a, text-b")
	if c.w.calledVerb("pull") {
		t.Fatalf("pulled for an id the mainnet does not decide: %q", c.w.calls())
	}
}

// On another network, an id without a pin is its engine tag: pulled as it
// is, never copied, the miner's serve gate checking it against that registry.
func TestModelInitPullsAnUnpinnedIDElsewhere(t *testing.T) {
	c := newModelInitCase(t, "other", "llama3.1:8b-instruct-q4_K_M")
	h, src := c.w.blob("an unpinned model")
	c.w.lib("llama3.1:8b-instruct-q4_K_M", h, src)
	c.run()
	if c.code != 0 || !c.w.called("pull llama3.1:8b-instruct-q4_K_M") || c.w.calledVerb("cp") || !c.w.called("pull "+c.embed) {
		t.Fatalf("exit %d, calls %q", c.code, c.w.calls())
	}
}

// Pins that are not an id, a tag and a sha256, or that name the id twice, are refused before any pull.
func TestModelInitRefusesBadPins(t *testing.T) {
	for name, pins := range map[string]string{
		"short sha":   "text-a ns/model-a:q4 abc\n",
		"upper sha":   "text-a ns/model-a:q4 " + strings.Repeat("A", 64) + "\n",
		"four fields": "text-a ns/model-a:q4 " + strings.Repeat("a", 64) + " more\n",
		"twice":       "text-a ns/model-a:q4 " + strings.Repeat("a", 64) + "\ntext-a ns/model-c:q4 " + strings.Repeat("b", 64) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := newModelInitCase(t, "mainnet", "text-a")
			c.env["DENDRA_MODEL_PINS"] = pins
			c.run()
			c.mustStop("DENDRA_MODEL_PINS")
			if c.w.calledVerb("pull") {
				t.Fatalf("pulled with bad pins: %q", c.w.calls())
			}
		})
	}
}

// The publisher moved the tag to a manifest that keeps the decided model layer and adds a layer (an adapter changes
// the weights served, params or a template the answers): refused before the copy, the miner stopped.
func TestModelInitRefusesAnAddedLayer(t *testing.T) {
	for _, kind := range []string{"adapter", "params", "projector"} {
		t.Run(kind, func(t *testing.T) {
			c := newModelInitCase(t, "mainnet", "text-a")
			c.w.lib(c.tagA, c.hexA, c.srcA, kind)
			c.run()
			c.mustStop("manifest of "+c.tagA, "not the decided")
			if c.w.calledVerb("cp") || c.w.called("pull "+c.embed) {
				t.Fatalf("model-init went on after the refusal: %q", c.w.calls())
			}
		})
	}
}

// A copy whose manifest is not the tag's (the model layer kept, an adapter added) is refused after the copy.
func TestModelInitChecksTheIDManifestAfterTheCopy(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	ad, _ := c.w.blob("an adapter")
	c.w.flag("cp-wrong", "model "+c.hexA+"\nadapter "+ad+"\n")
	c.run()
	c.mustStop("manifest of text-a", ad)
}

// Manifest pins that are missing for the tag, not hex, listed twice, or without the pinned model layer are refused
// before any pull.
func TestModelInitRefusesBadManifests(t *testing.T) {
	good := func(c *modelInitCase) string { return c.w.decided(c.tagA, c.hexA) }
	for name, mans := range map[string]func(c *modelInitCase) string{
		"missing":      func(c *modelInitCase) string { return "ns/model-b:q8 " + strings.Repeat("a", 64) + "\n" },
		"empty":        func(c *modelInitCase) string { return c.tagA + "\n" },
		"not hex":      func(c *modelInitCase) string { return c.tagA + " " + good(c) + " xyz\n" },
		"twice":        func(c *modelInitCase) string { return c.tagA + " " + good(c) + "\n" + c.tagA + " " + good(c) + "\n" },
		"no model one": func(c *modelInitCase) string { return c.tagA + " " + strings.Repeat("b", 64) + "\n" },
	} {
		t.Run(name, func(t *testing.T) {
			c := newModelInitCase(t, "mainnet", "text-a")
			c.w.lib(c.tagA, c.hexA, c.srcA)
			c.env["DENDRA_MODEL_MANIFESTS"] = mans(c)
			c.run()
			c.mustStop("DENDRA_MODEL_MANIFESTS")
			if c.w.calledVerb("pull") {
				t.Fatalf("pulled with bad manifest pins: %q", c.w.calls())
			}
		})
	}
}

// The embedder is pinned like a work model: a moved tag, a damaged layer or an added layer stops the miner.
func TestModelInitRefusesAnEmbedderNotPinned(t *testing.T) {
	t.Run("moved", func(t *testing.T) {
		c := newModelInitCase(t, "mainnet", "text-a")
		c.w.lib(c.tagA, c.hexA, c.srcA)
		other, src := c.w.blob("an embedder pushed later")
		c.w.lib(c.embed, other, src)
		c.run()
		c.mustStop("the embedder "+c.embed, "not the pinned "+c.hexE)
	})
	t.Run("damaged", func(t *testing.T) {
		c := newModelInitCase(t, "mainnet", "text-a")
		c.w.lib(c.tagA, c.hexA, c.srcA)
		_, bad := c.w.blob("a damaged embedder")
		c.w.lib(c.embed, c.hexE, bad)
		c.run()
		c.mustStop("damaged")
	})
	t.Run("adapter", func(t *testing.T) {
		c := newModelInitCase(t, "mainnet", "text-a")
		c.w.lib(c.tagA, c.hexA, c.srcA)
		c.w.lib(c.embed, c.hexE, c.srcE, "adapter")
		c.run()
		c.mustStop("manifest of " + c.embed)
	})
	t.Run("checked", func(t *testing.T) {
		c := newModelInitCase(t, "mainnet", "text-a")
		c.w.lib(c.tagA, c.hexA, c.srcA)
		c.run()
		if c.code != 0 || !strings.Contains(c.out, "the embedder "+c.embed+" is pulled with its pinned weights") {
			t.Fatalf("exit %d: the embedder is not said checked", c.code)
		}
	})
}

// Another embedder is refused on the mainnet before any pull, and pulled as it is on another network.
func TestModelInitAnotherEmbedder(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.env["DENDRA_EMBED_API_MODEL"] = "other-embed"
	c.run()
	c.mustStop("other-embed", "remove that line from the .env")
	if c.w.calledVerb("pull") {
		t.Fatalf("pulled with another embedder on the mainnet: %q", c.w.calls())
	}
	c = newModelInitCase(t, "other", "llama3.1:8b-instruct-q4_K_M")
	h, src := c.w.blob("an unpinned model")
	c.w.lib("llama3.1:8b-instruct-q4_K_M", h, src)
	oh, osrc := c.w.blob("another embedder")
	c.w.lib("other-embed", oh, osrc)
	c.env["DENDRA_EMBED_API_MODEL"] = "other-embed"
	c.run()
	if c.code != 0 || !c.w.called("pull other-embed") {
		t.Fatalf("exit %d, calls %q", c.code, c.w.calls())
	}
}

// The shipped pins agree with themselves: each pinned tag has one manifest line, of lowercase sha256 digests that list
// its model layer, and the embedder's and the judge's manifests list their model layers.
func TestModelInitManifestsCoverEveryPin(t *testing.T) {
	doc := modelInitCompose(t)
	env, err := modelInitEnv(modelInitService(t, doc, "model-init"), modelInitDotenv("mainnet", "text-8gb"))
	if err != nil {
		t.Fatal(err)
	}
	hex := regexp.MustCompile(`^[0-9a-f]{64}$`)
	mans := map[string][]string{}
	for _, line := range strings.Split(env["DENDRA_MODEL_MANIFESTS"], "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if _, twice := mans[f[0]]; twice || len(f) < 3 {
			t.Fatalf("manifest line %q: listed twice or with less than two digests", line)
		}
		for _, d := range f[1:] {
			if !hex.MatchString(d) {
				t.Fatalf("manifest line %q: %q is not a sha256", line, d)
			}
		}
		mans[f[0]] = f[1:]
	}
	pins := 0
	for _, line := range strings.Split(env["DENDRA_MODEL_PINS"], "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		pins++
		if !modelInitHas(mans[f[1]], f[2]) {
			t.Fatalf("the pin %q has no manifest listing its model layer: %v", line, mans[f[1]])
		}
	}
	if pins == 0 || pins != len(mans) {
		t.Fatalf("%d pins, %d manifests", pins, len(mans))
	}
	e := strings.Fields(env["DENDRA_EMBED_PIN"])
	if len(e) != 2 || !modelInitHas(strings.Fields(env["DENDRA_EMBED_MANIFEST"]), e[1]) {
		t.Fatalf("the embedder's manifest %q does not list its pinned layer %v", env["DENDRA_EMBED_MANIFEST"], e)
	}
	jenv, err := modelInitEnv(modelInitService(t, doc, "judge-model-init"), map[string]string{"DENDRA_NETWORK": "mainnet"})
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Fields(jenv["DENDRA_JUDGE_PIN"])
	if len(j) != 3 || !modelInitHas(strings.Fields(jenv["DENDRA_JUDGE_MANIFEST"]), j[2]) {
		t.Fatalf("the judge's manifest %q does not list its pinned layer %v", jenv["DENDRA_JUDGE_MANIFEST"], j)
	}
}

// The service judge-model-init: in the judge profile, on the CPU engine, with the judge's store mounted read-only where
// its shell reads it, the memory read from MemTotal, the floor from the .env, and its pin the miner's judge model.
func TestJudgeModelInitServiceShape(t *testing.T) {
	doc := modelInitCompose(t)
	svc := modelInitService(t, doc, "judge-model-init")
	if p, _ := svc["profiles"].([]any); len(p) != 1 || p[0] != "judge" {
		t.Fatalf("judge-model-init is in the profiles %v, not [judge]", svc["profiles"])
	}
	env, err := modelInitEnv(svc, map[string]string{"DENDRA_NETWORK": "mainnet", "DENDRA_MOE_CPU_MIN_RAM_MB": "30000"})
	if err != nil {
		t.Fatal(err)
	}
	if env["OLLAMA_HOST"] != "http://ollama-cpu:11434" || !modelInitHas(modelInitDependsOn(svc), "ollama-cpu") {
		t.Fatalf("judge-model-init does not talk to the CPU engine: OLLAMA_HOST %q, depends_on %v", env["OLLAMA_HOST"], modelInitDependsOn(svc))
	}
	store := env["DENDRA_JUDGE_STORE"]
	if store == "" || !modelInitHas(modelInitVolumes(svc), "ollama-judge-models:"+store+":ro") {
		t.Fatalf("the judge's store is not mounted read-only at DENDRA_JUDGE_STORE %q: %v", store, modelInitVolumes(svc))
	}
	if !modelInitHas(modelInitVolumes(modelInitService(t, doc, "ollama-cpu")), "ollama-judge-models:/ollama/.ollama") {
		t.Fatal("the CPU engine does not keep its models in ollama-judge-models")
	}
	if env["DENDRA_MEMINFO"] != "/proc/meminfo" || env[judgerole.MinRAMEnv] != "30000" || env["DENDRA_NETWORK"] != "mainnet" {
		t.Fatalf("the memory, the floor or the network do not reach the shell: %q %q %q", env["DENDRA_MEMINFO"], env[judgerole.MinRAMEnv], env["DENDRA_NETWORK"])
	}
	if env2, _ := modelInitEnv(svc, map[string]string{"DENDRA_NETWORK": "mainnet"}); env2[judgerole.MinRAMEnv] != "" || env2[judgerole.ModelEnv] != "" {
		t.Fatalf("an empty .env gives the floor %q and the model %q: the default is the shell's, as the miner's", env2[judgerole.MinRAMEnv], env2[judgerole.ModelEnv])
	}
	pin := strings.Fields(env["DENDRA_JUDGE_PIN"])
	if len(pin) != 3 || pin[0] != judgerole.DefaultModel || pin[1] != judgerole.DefaultModel || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(pin[2]) {
		t.Fatalf("DENDRA_JUDGE_PIN is %q, not the judge model %s, its engine tag and a sha256", env["DENDRA_JUDGE_PIN"], judgerole.DefaultModel)
	}
	modelInitShell(t, svc)
}

func TestJudgeModelPullHasBoundedRetries(t *testing.T) {
	doc := modelInitCompose(t)
	init := modelInitService(t, doc, "judge-model-init")
	if got := init["restart"]; got != "on-failure:3" {
		t.Fatalf("the judge model pull must stop after three retries: restart = %v", got)
	}
}

// judgeInitCase is the shipped judge-model-init run on a world with a fabricated pin.
type judgeInitCase struct {
	w         *modelInitWorld
	shell     string
	env       map[string]string
	tag, hexJ string
	srcJ, out string
	code      int
}

func newJudgeInitCase(t *testing.T, network string, ramKB int64) *judgeInitCase {
	t.Helper()
	svc := modelInitService(t, modelInitCompose(t), "judge-model-init")
	c := &judgeInitCase{w: newModelInitWorld(t), shell: modelInitShell(t, svc), tag: "judge-x:30b-q4"}
	env, err := modelInitEnv(svc, map[string]string{"DENDRA_NETWORK": network})
	if err != nil {
		t.Fatal(err)
	}
	c.env = env
	c.hexJ, c.srcJ = c.w.blob("the judge's weights")
	c.env["DENDRA_JUDGE_PIN"] = c.tag + " " + c.tag + " " + c.hexJ
	c.env["DENDRA_JUDGE_MANIFEST"] = c.w.decided(c.tag, c.hexJ)
	c.env["DENDRA_JUDGE_STORE"] = c.w.store
	c.env["DENDRA_JUDGE_FETCH_STORE"] = c.w.store
	c.env["DENDRA_MEMINFO"] = c.w.meminfo
	c.meminfo(fmt.Sprintf("MemTotal:       %d kB\nMemFree:         1000 kB\nMemAvailable:   %d kB\n", ramKB, ramKB/2))
	return c
}

func (c *judgeInitCase) meminfo(body string) {
	if err := os.WriteFile(c.w.meminfo, []byte(body), 0o644); err != nil {
		c.w.t.Fatal(err)
	}
}

func (c *judgeInitCase) run() {
	c.out, c.code = c.w.run(c.shell, c.env)
	c.w.t.Logf("exit %d, calls %q:\n%s", c.code, c.w.calls(), c.out)
}

func (c *judgeInitCase) mustFail(words ...string) {
	t := c.w.t
	t.Helper()
	if c.code == 0 {
		t.Fatal("judge-model-init succeeded")
	}
	for _, word := range words {
		if !strings.Contains(c.out, word) {
			t.Fatalf("the output does not say %q", word)
		}
	}
}

const judgeInitRoomyKB = 64 * 1024 * 1024

// Above the floor, the pinned tag is pulled and its model layer checked in the judge's store; the id is the tag, so
// nothing is copied.
func TestJudgeModelInitPullsThePinnedWeights(t *testing.T) {
	c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
	c.w.lib(c.tag, c.hexJ, c.srcJ)
	c.run()
	if c.code != 0 || !c.w.called("pull "+c.tag) || c.w.calledVerb("cp") || c.w.engineModel(c.tag) != c.hexJ {
		t.Fatalf("exit %d, calls %q", c.code, c.w.calls())
	}
}

// The judge's tag moved, or its file is damaged: refused, the judge left without its model.
func TestJudgeModelInitRefusesOtherWeights(t *testing.T) {
	t.Run("moved", func(t *testing.T) {
		c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
		other, src := c.w.blob("a judge pushed later")
		c.w.lib(c.tag, other, src)
		c.run()
		c.mustFail("not the pinned "+c.hexJ, other)
	})
	t.Run("damaged", func(t *testing.T) {
		c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
		_, bad := c.w.blob("a damaged judge")
		c.w.lib(c.tag, c.hexJ, bad)
		c.run()
		c.mustFail("damaged")
	})
	t.Run("adapter", func(t *testing.T) {
		c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
		c.w.lib(c.tag, c.hexJ, c.srcJ, "adapter")
		c.run()
		c.mustFail("manifest of "+c.tag, "not the pinned")
	})
	t.Run("manifest without the model layer", func(t *testing.T) {
		c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
		c.w.lib(c.tag, c.hexJ, c.srcJ)
		c.env["DENDRA_JUDGE_MANIFEST"] = strings.Repeat("c", 64)
		c.run()
		c.mustFail("DENDRA_JUDGE_MANIFEST")
		if c.w.calledVerb("pull") {
			t.Fatalf("pulled with a bad judge manifest: %q", c.w.calls())
		}
	})
}

// Under the floor, nothing is pulled and the line says the memory, the floor and where each is read; the service
// ends in success, a decision and not a failure.
func TestJudgeModelInitLeavesASmallMachineAlone(t *testing.T) {
	c := newJudgeInitCase(t, "mainnet", 16*1024*1024)
	c.w.lib(c.tag, c.hexJ, c.srcJ)
	c.run()
	if c.code != 0 || c.w.calledVerb("pull") {
		t.Fatalf("exit %d, calls %q", c.code, c.w.calls())
	}
	for _, word := range []string{"16384 MiB", "MemTotal", "26000 MiB", judgerole.MinRAMEnv, "not pulled"} {
		if !strings.Contains(c.out, word) {
			t.Fatalf("the line does not say %q", word)
		}
	}
}

// A memory that cannot be read is not a pass: nothing pulled, a failure.
func TestJudgeModelInitUnreadMemoryIsNoPass(t *testing.T) {
	for name, body := range map[string]string{"no MemTotal": "MemFree: 1000 kB\n", "not a figure": "MemTotal: lots kB\n", "no file": "-"} {
		t.Run(name, func(t *testing.T) {
			c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
			c.w.lib(c.tag, c.hexJ, c.srcJ)
			if body == "-" {
				_ = os.Remove(c.w.meminfo)
			} else {
				c.meminfo(body)
			}
			c.run()
			c.mustFail("could not be read")
			if c.w.calledVerb("pull") {
				t.Fatalf("pulled on an unread memory: %q", c.w.calls())
			}
		})
	}
}

// The shell's floor is the miner's judge gate (judgerole.ReadGate, the port of deploy/hw_probe.sh's MOE_CPU_MIN_RAM_MB
// rule): for each memory and each value of DENDRA_MOE_CPU_MIN_RAM_MB, the shell pulls exactly when the gate is true.
func TestJudgeModelInitFloorIsTheJudgeGate(t *testing.T) {
	floors := []string{"", "20000", "24000", "25000", "26000", "30000", "abc", "-5"}
	rams := []int64{16000, 23999, 24000, 24999, 25000, 25999, 26000, 29999, 30000, 64000}
	n := 0
	for _, floor := range floors {
		for _, ram := range rams {
			c := newJudgeInitCase(t, "mainnet", ram*1024+1023)
			c.w.lib(c.tag, c.hexJ, c.srcJ)
			if floor != "" {
				c.env[judgerole.MinRAMEnv] = floor
			}
			c.out, c.code = c.w.run(c.shell, c.env)
			mb := ram
			gate, why := judgerole.ReadGate(&mb, func(k string) string {
				if k == judgerole.MinRAMEnv {
					return floor
				}
				return ""
			})
			pulled := c.w.called("pull " + c.tag)
			if pulled != (gate == judgerole.GateTrue) || c.code != 0 {
				t.Errorf("floor %q, %d MiB: the shell pulled %v (exit %d), the judge gate says %s (%s):\n%s", floor, ram, pulled, c.code, gate, why, c.out)
			}
			n++
		}
	}
	t.Logf("JUDGE_INIT_FLOOR cases=%d", n)
}

// A judge model other than the pinned one: refused on the mainnet before any pull, pulled as it is elsewhere.
func TestJudgeModelInitOtherModel(t *testing.T) {
	c := newJudgeInitCase(t, "mainnet", judgeInitRoomyKB)
	c.env[judgerole.ModelEnv] = "mistral-nemo"
	c.run()
	c.mustFail("mistral-nemo", c.tag)
	if c.w.calledVerb("pull") {
		t.Fatalf("pulled a judge without a pin on the mainnet: %q", c.w.calls())
	}
	c = newJudgeInitCase(t, "other", judgeInitRoomyKB)
	c.env[judgerole.ModelEnv] = "mistral-nemo"
	h, src := c.w.blob("mistral-nemo")
	c.w.lib("mistral-nemo", h, src)
	c.run()
	if c.code != 0 || !c.w.called("pull mistral-nemo") {
		t.Fatalf("exit %d, calls %q", c.code, c.w.calls())
	}
}

func TestModelInitNamesItsDockerVolume(t *testing.T) {
	base := modelInitCompose(t)
	path := filepath.Join(composeRepoRoot(t), "deploy", "mainnet-miner", "docker-compose.cpu.yml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cpu map[string]any
	if err := yaml.Unmarshal(raw, &cpu); err != nil {
		t.Fatal(err)
	}
	volumes := base["volumes"].(map[string]any)
	for _, test := range []struct {
		doc                    map[string]any
		service, volume, mount string
	}{
		{base, "model-init", "ollama-models", "/engine-models"},
		{base, "judge-model-init", "ollama-judge-models", "/model-store"},
		{cpu, "model-init", "ollama-judge-models", "/engine-models"},
	} {
		svc := modelInitService(t, test.doc, test.service)
		env := svc["environment"].(map[string]any)
		name := volumes[test.volume].(map[string]any)["name"]
		if !modelInitHas(modelInitVolumes(svc), test.volume+":"+test.mount) || env["DENDRA_MODEL_VOLUME"] != name {
			t.Errorf("%s at %s reports volume %v, want %q", test.service, test.mount, env["DENDRA_MODEL_VOLUME"], name)
		}
	}
}

func TestModelInitCPUJudgePullsOnlyEmbedder(t *testing.T) {
	c := newModelInitCase(t, "mainnet", defaultJudgeModel)
	c.env["DENDRA_CPU_JUDGE"] = "1"
	c.run()
	if c.code != 0 || !c.w.called("pull "+c.embed) || c.w.called("pull "+defaultJudgeModel) || c.w.calledVerb("cp") {
		t.Fatalf("CPU judge embedder init exit %d: %s", c.code, c.out)
	}
}

func TestModelInitUsesCardSelection(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	p := filepath.Join(c.w.dir, "card-choice")
	if err := os.WriteFile(p, []byte("text-a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	c.env["DENDRA_CARD_CHOICE"] = p
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.env["DENDRA_MODEL_ID"] = "text-b"
	c.run()
	if c.code != 0 || !c.w.called("pull "+c.tagA) || c.w.called("pull ns/model-b:q8") {
		t.Fatal(c.out, c.w.calls())
	}
}

func TestPausedModelInitIgnoresOldReceipt(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.env["DENDRA_WORK_MODEL_PAUSED"] = "1"
	c.run()
	if c.code != 0 || c.w.called("pull "+c.tagA) || !c.w.called("pull "+c.embed) {
		t.Fatal(c.out, c.w.calls())
	}
}

func TestModelInitUsesTheVerifiedFetcher(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	for _, opt := range []string{"DENDRA_MODEL_FETCH", "DENDRA_MODEL_MIRRORS", "DENDRA_MODEL_IMPORT"} {
		if _, ok := c.env[opt]; !ok {
			t.Fatalf("model-init does not pass %s to the shell", opt)
		}
	}
	c.env["DENDRA_MODEL_FETCH"] = filepath.Join(c.w.dir, "missing-fetcher")
	c.run()
	c.mustStop("the pull of " + c.tagA + " failed")
	if c.w.calledVerb("pull") || c.w.calledVerb("cp") {
		t.Fatalf("model-init bypassed the verified fetcher: %v", c.w.calls())
	}
}

func TestEngineVolumesStagesTheReleaseFetcher(t *testing.T) {
	doc := modelInitCompose(t)
	volumes := modelInitService(t, doc, "engine-volumes")
	if !modelInitHas(modelInitVolumes(volumes), "model-tools:/data/state") {
		t.Fatal("engine-volumes does not stage its helper in the shared tool volume")
	}
	for _, name := range []string{"model-init", "judge-model-init"} {
		svc := modelInitService(t, doc, name)
		if !modelInitHas(modelInitVolumes(svc), "model-tools:/model-tools:ro") {
			t.Fatalf("%s cannot read the helper from the tool volume", name)
		}
	}
	src := filepath.Join(t.TempDir(), "miner")
	if err := os.WriteFile(src, []byte("release executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := stageModelFetcher(dst, src); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dst, "dendra-miner")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o555 {
		t.Fatalf("the fetcher is not executable: %v, %v", info, err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "release executable" {
		t.Fatalf("the staged helper does not match the image's binary: %q, %v", body, err)
	}
}

func TestModelImportBindIsOptIn(t *testing.T) {
	doc := modelInitCompose(t)
	for _, name := range []string{"model-init", "judge-model-init"} {
		svc := modelInitService(t, doc, name)
		for _, volume := range svc["volumes"].([]any) {
			var target string
			switch spec := volume.(type) {
			case map[string]any:
				target, _ = spec["target"].(string)
			case string:
				// The source can contain colons, including a Compose variable default.
				if i := strings.LastIndexByte(spec, ':'); i >= 0 && !strings.HasPrefix(spec[i+1:], "/") {
					spec = spec[:i]
				}
				target = spec[strings.LastIndexByte(spec, ':')+1:]
			}
			if filepath.Clean(target) == "/model-import" {
				t.Fatalf("%s cannot start without the removable import folder", name)
			}
		}
	}
}

func TestModelEnginesKeepUnreferencedVerifiedBlobs(t *testing.T) {
	doc := modelInitCompose(t)
	for _, name := range []string{"ollama", "ollama-cpu"} {
		svc := modelInitService(t, doc, name)
		if got := svc["environment"].(map[string]any)["OLLAMA_NOPRUNE"]; got != "1" {
			t.Fatalf("%s can prune verified blobs before their manifest is published: OLLAMA_NOPRUNE=%q", name, got)
		}
	}
}

func TestModelInitRefusesAnAliasWithRelabeledLayers(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	pins := c.w.lib(c.tagA, c.hexA, c.srcA)
	c.w.flag("cp-wrong", fmt.Sprintf("config %s\nmodel %s\nprojector %s\ntemplate %s\n", pins[0], pins[1], pins[3], pins[2]))
	c.run()
	c.mustStop("manifest of text-a", "differs from")
}

func TestModelInitPassesReleaseIndexPins(t *testing.T) {
	workPin := strings.Repeat("a", 64)
	embedPin := strings.Repeat("b", 64)
	judgePin := strings.Repeat("c", 64)
	check := func(w *modelInitWorld, want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(w.world, "index-pins"))
		if err != nil || string(raw) != want {
			t.Fatalf("fetcher index pins = %q, want %q (%v)", raw, want, err)
		}
	}
	work := newModelInitCase(t, "mainnet", "text-a")
	work.w.lib(work.tagA, work.hexA, work.srcA)
	work.env["DENDRA_MODEL_INDEX_PINS"] = "unused " + judgePin + "\n" + work.tagA + " " + workPin
	work.env["DENDRA_EMBED_INDEX_PIN"] = embedPin
	work.run()
	if work.code != 0 {
		t.Fatal(work.out)
	}
	check(work.w, work.tagA+" "+workPin+"\n"+work.embed+" "+embedPin+"\n")

	judge := newJudgeInitCase(t, "mainnet", 40000*1024)
	judge.w.lib(judge.tag, judge.hexJ, judge.srcJ)
	judge.env["DENDRA_JUDGE_INDEX_PIN"] = judgePin
	judge.run()
	if judge.code != 0 {
		t.Fatal(judge.out)
	}
	check(judge.w, judge.tag+" "+judgePin+"\n")
}

func TestModelInitRefusesAmbiguousIndexPins(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-a")
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.env["DENDRA_MODEL_INDEX_PINS"] = c.tagA + " " + strings.Repeat("a", 64) + "\n" +
		c.tagA + " " + strings.Repeat("b", 64)
	c.run()
	c.mustStop("DENDRA_MODEL_INDEX_PINS")
	if c.w.calledVerb("pull") {
		t.Fatal("an ambiguous index pin reached the fetcher")
	}
}

func TestModelInitPreparesSuccessor(t *testing.T) {
	c := newModelInitCase(t, "mainnet", "text-b")
	c.env["DENDRA_PREPARE_MODEL"] = "text-a"
	c.w.lib(c.tagA, c.hexA, c.srcA)
	c.run()
	if c.code != 0 || c.w.engineModel("text-a") != c.hexA || c.w.called("cp "+c.tagA+" text-b") {
		t.Fatal(c.out)
	}
	bad := newModelInitCase(t, "mainnet", "text-a")
	bad.env["DENDRA_PREPARE_MODEL"] = "not-pinned"
	bad.run()
	bad.mustStop("not-pinned")
	if bad.w.calledVerb("pull") {
		t.Fatal(bad.w.calls())
	}
}
