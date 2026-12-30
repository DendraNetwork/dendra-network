package selftest

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

// The probe a job's own calls run.
const (
	probePrompt = "Reply with one word: ready."
	probeTokens = 64
)

// Default inference and judge endpoints.
const (
	defaultEndpoint = "http://localhost:11434"
	defaultModel    = "llama3.1:8b-instruct-q4_K_M"
)

var modelServices = []string{"ollama", "ollama-cpu"}

func modelService(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	for _, s := range modelServices {
		if host == s {
			return s
		}
	}
	return ""
}

func modelFixes(endpoint, embedModel string) (string, string) {
	svc := modelService(endpoint)
	if svc == "" {
		where := "the model server at " + endpoint + " is none of the kit's services (" + strings.Join(modelServices, ", ") +
			"), so no compose command is written for it: "
		em := embedModel
		if em == "" {
			em = "the embedding model"
		}
		return where + "read its logs and its model list (ollama list) where it runs",
			where + "pull " + em + " into it where it runs (ollama pull)"
	}
	return slotCompose() + "logs --tail 50 " + svc + "; " + slotCompose() + "exec " + svc + " ollama list",
		"check " + hostcmd.Logs("model-init") + " and review the pinned model settings with " + hostcmd.Reinstall("")
}

// judgeEndpoint returns DENDRA_JUDGE_ENDPOINT, else OLLAMA_ENDPOINT, else the default.
func judgeEndpoint(env Env) string {
	if v := env["DENDRA_JUDGE_ENDPOINT"]; v != "" {
		return v
	}
	return env.Get("OLLAMA_ENDPOINT", defaultEndpoint)
}

// Surface a memory hold separately from an engine failure.
func heldByGuard(c *Ctx, endpoint string) string {
	if strings.TrimRight(endpoint, "/") != strings.TrimRight(judgeEndpoint(c.Env), "/") {
		return ""
	}
	doc, _ := c.heartbeat()
	state, jm, _ := judgeMemoryBlock(doc, c.now())
	if state != "read" || jm["gate"] != "closed" {
		return ""
	}
	why, _ := jm["gate_why"].(string)
	why = orText(why, "no reason given")
	return clip(oneLine(why), 160)
}

// c7Model measures a short generation and an embedding through the job engine. Latency is informational.
func c7Model(ctx context.Context, c *Ctx) Result {
	id, name := "C7", Names["C7"]
	if backend := c.Env.Get("BACKEND", "ollama"); backend != "ollama" {
		return result(id, name, Unmeasured, "backend '"+backend+"': this probe speaks to Ollama only", "", "")
	}
	e := &engine.Engine{Name: "ollama", Endpoint: c.Env.Get("OLLAMA_ENDPOINT", defaultEndpoint),
		Model: c.Env.Get("OLLAMA_MODEL", defaultModel), EmbedMode: "backend", EmbedModel: c.Env.Get("DENDRA_EMBED_API_MODEL", "")}
	if held := heldByGuard(c, e.Endpoint); held != "" {
		return result(id, name, Unmeasured, "not run: the memory guard holds the judge's engine closed ("+held+")",
			"this miner answers with the model the judge's engine holds, and a probe would load it now: "+
				"the guard exists to refuse that load while the machine lacks room (check C12 reads it)", "")
	}
	t0 := time.Now()
	out, _, outTok, err := e.Generate(probePrompt, probeTokens, 0)
	if err != nil {
		fix, _ := modelFixes(e.Endpoint, "")
		return result(id, name, KO, fmt.Sprintf("%s on %s did not answer a generation: %T", e.Model, e.Endpoint, err),
			clip(err.Error(), 200)+" -- every job goes through this same call", fix)
	}
	tGen := time.Since(t0)
	if strings.TrimSpace(out) == "" {
		return result(id, name, KO, e.Model+" returned an empty answer", "a job answered this way is an empty answer", "")
	}
	if e.EmbedModel == "" {
		return result(id, name, KO, "DENDRA_EMBED_API_MODEL is empty",
			"every answer is embedded before it is committed (DENDRA_EMBED_MODE=backend); a backend that cannot embed fails the job",
			"check the pinned embedding model settings with "+hostcmd.Reinstall(""))
	}
	t1 := time.Now()
	v, err := e.Embedding("availability probe")
	tEmb := time.Since(t1)
	if err != nil || v == "" {
		_, fix := modelFixes(e.Endpoint, e.EmbedModel)
		return result(id, name, KO, "the embedding model "+e.EmbedModel+" returned no vector",
			"every answer is embedded before it is committed; a backend that cannot embed fails the job", fix)
	}
	return result(id, name, OK, fmt.Sprintf("%s: %d token(s) in %.1f s; %s: %d dimensions in %.1f s", e.Model, outTok,
		tGen.Seconds(), e.EmbedModel, len(strings.Split(v, ",")), tEmb.Seconds()),
		"latency is reported, not judged: this check reads no response budget to judge it against", "")
}
