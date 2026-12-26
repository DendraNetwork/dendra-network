package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The Discord bot is a program apart, with no access to the chain, and when
// it stops its filter of recovery phrases stops with it, in silence. So it is watched from here, from outside: the
// container's state and its health check, which says whether Discord still answers the bot.

// botRestartsFire is the count of automatic restarts worth a first message. The container's restart: unless-stopped
// (dendra/ops/hote/mainnet-host/compose/bot.yml) never gives up, so a bot that keeps stopping is up at most readings:
// its count is what shows it. Docker sets the count back to zero when the container is recreated, and when someone
// starts the same container by hand: the message gives it as a floor.
const botRestartsFire = 3

// botRestartsStep is the count the last message was due at: 3, 6, 12, 24... A loop has no end of its own, and one
// message a restart would bury the channel.
func botRestartsStep(restarts int) int {
	step := botRestartsFire
	for restarts/2 >= step {
		step *= 2
	}
	return step
}

// Once the bot is reinstalled on the host, the owner sets DENDRA_ALERT_BOT_EXPECTED=1 and the check turns from
// "watch the container if there is one" into "the bot must be there, and must be watchable":
//   - bot-missing: no container exists for the bot. Without the setting that is quiet (not deployed yet, or taken
//     down on purpose); with it, a bot that vanished (a removed container, a renamed compose project) would stay
//     off for good with nothing to say so.
//   - bot-blind: the container runs but reports no health check. The health check is the only signal that Discord
//     still answers the bot (community/discord-bot/compose.yml), so without it the loss of the connection, which
//     stops the filter of recovery phrases in silence, cannot be seen.

// checkBot fires when the bot's container exists and does not run, or keeps restarting. No container at all is
// quiet unless the bot is expected on this host: the bot is not deployed yet, or its owner took it down with `down`.
func (a *app) checkBot(ctx context.Context) checkResult {
	read := "docker ps -a --filter label=com.docker.compose.project=" + a.cfg.botProject
	out, err := a.readCmd(ctx, "docker", "ps", "-a", "-q",
		"--filter", "label=com.docker.compose.project="+a.cfg.botProject,
		"--filter", "label=com.docker.compose.service="+a.cfg.botService)
	if err != nil {
		return checkResult{Err: err}
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		if a.cfg.botExpected {
			return checkResult{Findings: []finding{{
				Key: "bot-missing", Fingerprint: "missing",
				Text: fmt.Sprintf("The Discord bot is expected on this host (%s=1) and no container exists for service %s of project %s. Its filter of recovery phrases, tickets and journal are off.",
					setBotExpected, clean(a.cfg.botService, 40), clean(a.cfg.botProject, 40)),
				Read: read,
			}}}
		}
		return checkResult{Note: "no container for the Discord bot: not deployed, or taken down on purpose"}
	}
	if len(ids) != 1 {
		return checkResult{Err: fmt.Errorf("docker ps found %d containers for the Discord bot, expected one", len(ids))}
	}
	out, err = a.readCmd(ctx, "docker", "inspect", ids[0])
	if err != nil {
		return checkResult{Err: err}
	}
	var insp []struct {
		RestartCount *int `json:"RestartCount"`
		State        *struct {
			Status    *string `json:"Status"`
			ExitCode  *int    `json:"ExitCode"`
			OOMKilled *bool   `json:"OOMKilled"`
			Health    *struct {
				Status *string `json:"Status"`
			} `json:"Health"`
		} `json:"State"`
	}
	if err := json.Unmarshal(out, &insp); err != nil || len(insp) != 1 || insp[0].RestartCount == nil || insp[0].State == nil ||
		insp[0].State.Status == nil || *insp[0].State.Status == "" || insp[0].State.ExitCode == nil || insp[0].State.OOMKilled == nil {
		return checkResult{Err: errors.New("docker inspect gave no RestartCount, State.Status, State.ExitCode and State.OOMKilled for the bot's container")}
	}
	restarts, state := *insp[0].RestartCount, insp[0].State
	if !knownContainerState(*state.Status) {
		return checkResult{Findings: []finding{{
			Key: "bot-unreadable", Fingerprint: "unreadable",
			Text: "Docker reported an unrecognized state for the Discord bot.", Read: read,
		}}}
	}
	if *state.Status != "running" {
		why := ""
		if *state.OOMKilled {
			why = ", killed out of memory"
		}
		return checkResult{Findings: []finding{{
			Key: "bot-down", Fingerprint: "down",
			Text: fmt.Sprintf("The Discord bot is %s (exit code %d%s, %d restarts). Its filter of recovery phrases, tickets and journal are off.",
				*state.Status, *state.ExitCode, why, restarts),
			Read: read,
		}}}
	}
	if h := state.Health; h != nil && h.Status != nil && *h.Status == "unhealthy" {
		return checkResult{Findings: []finding{{
			Key: "bot-unhealthy", Fingerprint: "unhealthy",
			Text: "The Discord bot runs but Discord has not answered it for minutes. Its filter of recovery phrases, tickets and journal are off.",
			Read: read,
		}}}
	}
	note := fmt.Sprintf("Discord bot running, %d restarts", restarts)
	var fs []finding
	if a.cfg.botExpected && (state.Health == nil || state.Health.Status == nil || *state.Health.Status == "") {
		fs = append(fs, finding{
			Key: "bot-blind", Fingerprint: "blind",
			Text: "The Discord bot runs but its container reports no health check, so the loss of its Discord connection cannot be seen from here. Its filter of recovery phrases, tickets and journal would stop in silence.",
			Read: read,
		})
	}
	if restarts >= botRestartsFire {
		fs = append(fs, finding{
			Key: "bot-restarts", Fingerprint: strconv.Itoa(botRestartsStep(restarts)),
			Text: fmt.Sprintf("The Discord bot stopped and Docker started it again, at least %d times. Its log says why it stops.", restarts),
			Read: read,
		})
	}
	return checkResult{Note: note, Findings: fs}
}
