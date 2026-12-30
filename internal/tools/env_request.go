package tools

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
)

// WithVaultAsks records each ask zerops_env action=request opens under
// stateDir, so a second request for a key and vault whose ask is still open
// shows the person no second prompt (docs/spec-mate.md §5.8). Only a Mate's
// client draws an ask, so only a Mate's zcp records them.
func WithVaultAsks(stateDir string) EnvOption {
	return func(o *envOptions) { o.stateDir, o.asks = stateDir, true }
}

// WithAskCard offers request: this zcp serves a Mate, whose client draws the
// card that asks the person. WithVaultAsks implies it.
func WithAskCard() EnvOption {
	return func(o *envOptions) { o.asks = true }
}

// noAskCard answers a request where no Mate's client draws the card — a
// project outside a Mate, plain zcp: nothing was asked and nothing recorded,
// so the agent must not speak of a card or a request to decline.
func noAskCard(key string) *mcp.CallToolResult {
	name := strings.TrimSpace(key)
	if name == "" {
		name = "the value"
	}
	return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		"Nothing was asked: no Mate's card can ask the person here, so there is no request for them to answer or decline",
		fmt.Sprintf("Ask the person in one sentence to add %s themselves where this project's values are set (its variables in Zerops), and never to paste it into the chat. An app has its service's own value by its name; reference a Shared one in run.envVariables.", name)))
}

// envRequestResult is the answer to action=request: Requested when the
// person was asked, AlreadySet when the key is in that vault already.
// Declined (RFC 3339) is when the person declined this key and vault, on a
// repeat without again: nothing was asked.
// AlreadyAsked (RFC 3339) is when the open ask for this key and vault was
// made, on a repeat while it is open: the person's prompt is that one — Mate
// opens no second card for a key and vault whose card is open.
// Readers are the services whose deployed run.envVariables read the key now;
// RestartAfterSave names the running readers the person's card restarts on save.
type envRequestResult struct {
	Requested        *ops.EnvRequestResult `json:"requested,omitempty"`
	AlreadySet       *ops.EnvRequestResult `json:"alreadySet,omitempty"`
	AlreadyAsked     string                `json:"alreadyAsked,omitempty"`
	Declined         string                `json:"declined,omitempty"`
	Readers          []string              `json:"readers,omitempty"`
	RestartAfterSave []string              `json:"restartAfterSave,omitempty"`
	NextActions      string                `json:"nextActions"`
}

// requestVaultValue answers action=request for the vault resolveEnvTarget
// settled (input.Mate: the Mate's own). It writes nothing to the
// platform. With WithVaultAsks it records the ask it opens, answers a repeat
// for a key and vault whose ask is still open as requested with AlreadyAsked
// and tells the agent not to ask again, and counts an ask answered once the
// vault holds the key written since. A record that cannot be read or written
// never stops the ask: a second prompt is the lesser harm than none.
func requestVaultValue(ctx context.Context, client platform.Client, projectID, selfHostname string, options envOptions, input EnvInput) *mcp.CallToolResult {
	req, err := ops.EnvRequest(ctx, client, projectID, ops.EnvRequestInput{
		Hostname:   input.ServiceHostname,
		Project:    input.Project.Bool(),
		Key:        input.Key,
		Label:      input.Label,
		Why:        cmp.Or(input.Why, input.Reason),
		Sensitive:  input.Sensitive.Ptr(),
		Replace:    input.Replace.Bool(),
		ReplaceWhy: input.ReplaceWhy,
	})
	if err != nil {
		return convertError(err)
	}
	var open *ops.VaultAsk
	if options.stateDir != "" {
		if recorded, found, _ := ops.ReadVaultAsk(options.stateDir, req); found {
			switch {
			case !recorded.AnsweredBy(req) && !input.Again.Bool():
				open = &recorded
			case input.Again.Bool() || !req.AlreadySet:
				_ = ops.ReplaceVaultAsk(options.stateDir, req, recorded)
			default:
				ops.MarkVaultAskAnswered(options.stateDir, req, recorded)
			}
		}
	}
	declined := open != nil && !open.DeclinedAt.IsZero()
	if open != nil && !declined && req.AlreadySet {
		// The open ask replaces the held value: a repeat names that ask.
		req.AlreadySet, req.Replace = false, true
	}
	if req.AlreadySet {
		return jsonResult(envRequestResult{AlreadySet: req, NextActions: alreadySetWords(req, input.Mate.Bool())})
	}
	if declined {
		at := open.DeclinedAt.UTC().Format(time.RFC3339)
		goOn := "Go on without it. If the app cannot run without it"
		if req.Replace {
			goOn = "Go on with the saved one, which stays. If the app cannot run with it"
		}
		return jsonResult(envRequestResult{Declined: at, NextActions: fmt.Sprintf("The person declined the %s (%s) at %s, so nothing was asked. "+
			"%s, or they now want to give a value, ask with again=true and say in the why what fails.", req.Label, req.Key, at, goOn)})
	}
	plan := planRestart(ctx, client, projectID, input, selfHostname, []string{req.Key}, false)
	if open == nil && options.stateDir != "" {
		held, claimed, err := ops.ClaimVaultAsk(options.stateDir, req, ops.NewVaultAsk(req, time.Now()))
		if err == nil && !claimed {
			open = &held
		}
	}
	restart := restartAfterSaveWords(req.Key, plan, input, selfHostname, options.stateDir)
	answer := envRequestResult{
		Requested:        req,
		Readers:          plan.readers[req.Key],
		RestartAfterSave: targetNames(plan.targets),
		NextActions:      requestedWords(req, restart),
	}
	if open != nil {
		answer.AlreadyAsked = open.AskedAt.UTC().Format(time.RFC3339)
		answer.NextActions = alreadyAskedWords(req, answer.AlreadyAsked, restart)
	}
	return jsonResult(answer)
}

// envActionWithdraw is zerops_env's action that closes a request whose person
// said no in the chat instead of on its card.
const envActionWithdraw = "withdraw"

// envWithdrawResult is the answer to a withdraw: the ask Mate's engine closes,
// named by its key and vault as the request named it.
type envWithdrawResult struct {
	Withdrawn   ops.WithdrawnAsk `json:"withdrawn"`
	NextActions string           `json:"nextActions"`
}

// withdrawVaultValue answers action=withdraw for the vault resolveEnvTarget
// settled. The person's no in the chat is a decline like the card's own: the
// record keeps it, so no hand-over brings the value and a repeat asks nobody
// until again=true. An ask with no record still open is withdrawn all the
// same, since its card may stand.
func withdrawVaultValue(options envOptions, input EnvInput) *mcp.CallToolResult {
	req, err := ops.WithdrawEnvRequest(input.ServiceHostname, input.Project.Bool(), input.Key)
	if err != nil {
		return convertError(err)
	}
	if options.stateDir != "" {
		if _, err := ops.DeclineVaultAsk(options.stateDir, req, time.Now()); err != nil {
			return convertError(err)
		}
	}
	return jsonResult(envWithdrawResult{
		Withdrawn: ops.WithdrawnAsk{Key: req.Key, Scope: req.Scope, ServiceHostname: req.ServiceHostname},
		NextActions: fmt.Sprintf("The request for %s is closed and no longer waits on the person; no message follows. %sGo on without the value. "+
			"If they later want to give it, ask again with again=true.", req.Key, withdrawnDraftWords(req)),
	})
}

// withdrawnDraftWords names what a withdrawn Shared value leaves behind: a
// Draft handed over while it was asked for still brings it, empty.
func withdrawnDraftWords(req *ops.EnvRequestResult) string {
	if req.Scope != ops.EnvRequestScopeShared {
		return ""
	}
	return "If you handed a Draft over since you asked, hand it over again: it still brings the value, empty. "
}

// deleteShared answers the agent's delete of Shared keys.
func deleteShared(ctx context.Context, client platform.Client, projectID, selfHostname, stateDir string, input EnvInput, onProgress ops.ProgressCallback) *mcp.CallToolResult {
	done, err := deleteSharedValues(ctx, client, projectID, stateDir, input.Variables)
	if err != nil && len(done.deleted) == 0 {
		return convertError(err)
	}
	steps := envSteps{
		Input: input, Keys: done.deleted, SavedMeanwhile: done.saved, NeverSaved: done.neverSaved,
		Process: done.process, WithdrawnAsks: done.withdrawn, Refused: partWayRefusal(err),
	}
	if len(done.deleted) == 0 && len(input.Variables) > 0 {
		return jsonResult(envChangeResult{
			WithdrawnAsks: done.withdrawn,
			NextActions:   joinSentences(savedMeanwhileWords(done.saved), withdrawnAskWords(done.neverSaved)),
		})
	}
	return finishEnvChange(ctx, client, projectID, stateDir, selfHostname, steps, onProgress)
}

// sharedDelete is what one delete of Shared keys did.
type sharedDelete struct {
	deleted []string
	// saved are the keys only asked for that a person saved meanwhile, and
	// neverSaved those that still have no value.
	saved, neverSaved []string
	withdrawn         []ops.WithdrawnAsk // the requests it closed
	process           *platform.Process
}

// deleteSharedValues deletes from the Shared vault what one read of it holds.
// A key that was only asked for is never deleted there: its ask is taken back.
// A delete that fails puts back every open ask it took, so the person can
// still answer it; one Zerops refused part way names what it deleted.
func deleteSharedValues(ctx context.Context, client platform.Client, projectID, stateDir string, keys []string) (sharedDelete, error) {
	recorded := map[string]ops.VaultAsk{}
	if stateDir != "" {
		asks, _ := ops.SharedAsks(stateDir) // before the vault: an ask made or declined since stays
		for _, ask := range asks {
			recorded[ask.Key] = ask
		}
	}
	held, err := inventory.FetchProjectEnvs(ctx, client, projectID)
	if err != nil {
		return sharedDelete{}, err //nolint:wrapcheck // the platform's own words
	}
	left, asked, forgotten, err := withdrawAsks(stateDir, recorded, held, keys)
	if err != nil {
		restoreAsks(stateDir, forgotten)
		return sharedDelete{}, err
	}
	var done sharedDelete
	if len(left) > 0 || len(asked) == 0 {
		result, err := ops.DeleteProjectEnvs(ctx, client, held, left)
		if result != nil {
			done.deleted, done.process = result.Deleted, result.Process
		}
		if err != nil {
			restoreAsks(stateDir, slices.DeleteFunc(forgotten, func(ask ops.VaultAsk) bool {
				return !ask.AnsweredAt.IsZero() && slices.Contains(done.deleted, ask.Key)
			}))
			return done, err //nolint:wrapcheck // the platform's own words
		}
	}
	if len(asked) > 0 {
		now, err := inventory.FetchProjectEnvs(ctx, client, projectID)
		for _, key := range asked {
			if err == nil && holdsKey(now, key) {
				done.saved = append(done.saved, key)
			} else {
				done.neverSaved = append(done.neverSaved, key)
			}
		}
	}
	for _, ask := range forgotten {
		if ask.DeclinedAt.IsZero() && ask.AnsweredAt.IsZero() && !slices.Contains(done.saved, ask.Key) {
			done.withdrawn = append(done.withdrawn, ops.WithdrawnAsk{Key: ask.Key, Scope: ops.EnvRequestScopeShared})
		}
	}
	return done, nil
}

// restoreAsks records again the Shared asks a failed delete forgot; one asked
// anew since stands.
func restoreAsks(stateDir string, asks []ops.VaultAsk) {
	for _, ask := range asks {
		if _, _, err := ops.ClaimVaultAsk(stateDir, sharedAsk(ask.Key), ask); err != nil {
			fmt.Fprintf(os.Stderr, "zcp: the request for %s is forgotten though its delete failed: %v\n", ask.Key, err)
		}
	}
}

func sharedAsk(key string) *ops.EnvRequestResult {
	return &ops.EnvRequestResult{Key: key, Scope: ops.EnvRequestScopeShared}
}

func holdsKey(envs []platform.ProjectEnvVar, key string) bool {
	return slices.ContainsFunc(envs, func(env platform.ProjectEnvVar) bool { return env.Key == key })
}

// withdrawAsks forgets the recorded asks for the Shared keys the agent
// deletes, so a hand-over brings none of them empty (askedValues), and splits
// off the ones only asked for, which held lacks. One the person declined stays
// recorded: the decline outlives the agent's delete. forgotten are the asks it
// removed, also beside an error.
func withdrawAsks(stateDir string, recorded map[string]ops.VaultAsk, held []platform.ProjectEnvVar, keys []string) (left, asked []string, forgotten []ops.VaultAsk, err error) {
	for _, key := range keys {
		ask, wasAsked := recorded[key]
		isHeld := holdsKey(held, key)
		if wasAsked && (isHeld || ask.DeclinedAt.IsZero()) {
			removed, err := ops.ForgetVaultAsk(stateDir, sharedAsk(key), ask)
			if err != nil {
				return nil, nil, forgotten, err //nolint:wrapcheck // it names the ask
			}
			if removed {
				forgotten = append(forgotten, ask)
			}
		}
		if wasAsked && !isHeld {
			asked = append(asked, key)
		} else {
			left = append(left, key)
		}
	}
	return left, asked, forgotten, nil
}

// savedMeanwhileWords says which keys a person saved while the agent's delete
// of their ask ran, "" for none.
func savedMeanwhileWords(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return fmt.Sprintf("%s was only asked for when this delete began, and it exists now: a person saved it meanwhile. It stays; delete it again only if it must go.", namedKeys(keys))
}

// withdrawnAskWords answers a delete of keys that were only asked for.
func withdrawnAskWords(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return fmt.Sprintf("%s was asked for and never saved, so there was nothing to delete. The request is closed: no Draft brings it to another environment. If you handed a Draft over since you asked, hand it over again.", namedKeys(keys))
}

// declinedWords is what the agent does once the person declines a Shared value
// its app then runs without: the Mate's server tells zcp (zcp ask declined), so
// the next hand-over leaves it out, and only a Draft already handed over still
// brings it, empty (askedValues). "" for any other ask.
func declinedWords(req *ops.EnvRequestResult) string {
	if req.Scope != ops.EnvRequestScopeShared || req.Replace {
		return ""
	}
	return "If they decline, no later hand-over asks for it in another environment: only a Draft handed over since you asked needs handing over again. "
}

// vaultPlace is where a requested value goes, as the answer message names it:
// Shared/KEY, or api/KEY.
func vaultPlace(req *ops.EnvRequestResult) string {
	if req.Scope == ops.EnvRequestScopeService {
		return req.ServiceHostname + "/" + req.Key
	}
	return "Shared/" + req.Key
}

// alreadySetWords: nothing was asked, the key is referenced by name — a key
// of the Mate's own vault (ownVault) used as ownVaultUseWords say, since no
// app reads it — and a wrong saved value is replaced by asking with
// replace=true.
func alreadySetWords(req *ops.EnvRequestResult, ownVault bool) string {
	where := "the Shared vault"
	use := fmt.Sprintf("Reference it by name (`NAME: ${%s}` in run.envVariables) — its value is never read.", req.Key)
	switch {
	case ownVault:
		where = "your own vault, which only you read — no app does"
		use = ownVaultUseWords([]string{req.Key})
	case req.Scope == ops.EnvRequestScopeService:
		where = req.ServiceHostname + "'s vault"
		use = fmt.Sprintf("%s has it by its name — its value is never read.", req.ServiceHostname)
	}
	return fmt.Sprintf("%s is already in %s; nothing was asked. %s "+
		"If the saved value is wrong (a placeholder, an invalid or expired value), ask the person to replace it: the same request with replace=true and replaceWhy, "+
		"one line they read on what is wrong with it (it is not in Google's format).", req.Key, where, use)
}

// requestedWords is the agent's next step on an ask: say why in one sentence,
// never ask in the chat, wait for the message; then the readers restart.
func requestedWords(req *ops.EnvRequestResult, restart string) string {
	waiting := fmt.Sprintf("Now waiting on the person for the %s (%s).", req.Label, req.Key)
	if req.Replace {
		waiting = fmt.Sprintf("Now waiting on the person for a new %s (%s) to replace the saved one; the saved value stays until they save.", req.Label, req.Key)
	}
	return fmt.Sprintf("%s Tell them in one sentence why you need it, and nothing about how they give it. Never ask for the value in the chat. "+
		"A message of its own tells you how it ended: saved to %s, or declined. "+ops.SaidNoWords(`zerops_env action="withdraw"`)+"%s%s Continue with what does not need it, or end your turn.",
		waiting, vaultPlace(req), declinedWords(req), restart) + ops.CardPlace
}

// alreadyAskedWords is the agent's next step on a repeat while the ask is
// open: the person's prompt is that one, so it does not ask again.
func alreadyAskedWords(req *ops.EnvRequestResult, askedAt, restart string) string {
	return fmt.Sprintf("The person's prompt for the %s (%s) is already open, asked %s: do not ask again. "+
		"Tell them in one sentence that it waits for them, never how they give it. Never ask for the value in the chat. "+
		"A message of its own tells you how it ended: saved to %s, or declined; if one already said declined and they now want to give it, ask again with again=true. "+
		ops.SaidNoWords(`zerops_env action="withdraw"`)+"%s%s Continue with what does not need it, or end your turn.",
		req.Label, req.Key, askedAt, vaultPlace(req), declinedWords(req), restart) + ops.CardPlace
}

// ownVaultAskWords stand where a request names what restarts once the
// person saves, for a key of the Mate's own vault: nothing does, no app reads
// it, and the value is used with `zcp with` or `{{env:KEY}}`.
func ownVaultAskWords(key string) string {
	return fmt.Sprintf("Saving restarts nothing, and nothing needs it: %s goes to your own vault, which only you read — no app does. "+
		"Once the message says saved it is in this container a few seconds later, with no restart. ", key) + ownVaultUseWords([]string{key})
}

// restartAfterSaveWords names the running readers the card restarts on save.
// The service running this session and services that have the key only by
// name are never restarted by the card. A Shared value may be what main's
// deploy on a stage failed without: the restart runs the older code, so the
// agent is told what builds main there again.
func restartAfterSaveWords(key string, plan restartPlan, input EnvInput, selfHostname, stateDir string) string {
	switch {
	case plan.ownVault:
		return ownVaultAskWords(key)
	case plan.poolOwner:
		return "Saving restarts nothing. Once saved: " + poolEnvHint([]string{key}, input.ServiceHostname, false, heldLeaseWords(stateDir, input.ServiceHostname))
	case plan.boxOwner:
		return "Saving restarts nothing, and nothing needs it: " + boxEnvHint([]string{key}, input.ServiceHostname)
	case plan.unlisted:
		return fmt.Sprintf("Once saved, the person's card restarts the running services that read %s; the message names those it restarted and one that did not.", key)
	}
	parts := []string{"Saving restarts nothing."}
	if len(plan.targets) > 0 {
		parts = []string{fmt.Sprintf("Once saved, the person's card restarts %s, since a running process keeps the env it started with; the message names those it restarted and one that did not. Restart none of these yourself.",
			strings.Join(targetNames(plan.targets), ", "))}
	}
	if len(plan.targets) > 0 && plan.uncertain {
		parts = append(parts, "zcp could not read every service's deployed env, so this names each runtime that might read it.")
	}
	if plan.selfReads {
		parts = append(parts, fmt.Sprintf("%s reads it too but runs this session: never restart it; it takes the value at its next deploy.", selfHostname))
	}
	for _, name := range plan.idle {
		parts = append(parts, fmt.Sprintf("%s reads it but is not running: it takes the value when it starts.", name))
	}
	if len(plan.unreadKeys) > 0 {
		parts = append(parts, nothingReadsHint(plan.unreadKeys, input, false))
		if input.Project.Bool() {
			parts = append(parts, "That deploy takes the saved value.")
		}
	}
	if len(plan.byName) > 0 {
		parts = append(parts, fmt.Sprintf("Saving never restarts what has it only by its own name (%s), since that stops its dev server: when it says saved, restart the ones that need it (zerops_manage action=\"restart\").", strings.Join(plan.byName, ", ")))
	}
	if input.Project.Bool() {
		parts = append(parts, "If main's deploy to a stage failed without it, a restart runs the older code: call zerops_standup once it says saved, which builds main there again.")
	}
	return joinSentences(parts...)
}
