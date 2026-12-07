package overview

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// contractsScopedPrompt is the contracts prompt used under on: scope and
// conditions stated by the rules are kept, never widened.
//
//go:embed contracts_scoped.md
var contractsScopedPrompt string

// syncContractsScoped is SyncContracts under on: the same steps (ops runbooks
// routed by the legacy rules, which keep them out of standing memory), the
// scoped contracts prompt, and applyContractProposalsScoped for the model's
// proposals.
func (r *Runner) syncContractsScoped(ctx context.Context, st *store.State, s *State, run *Run, cutoff, now string) ([]string, error) {
	rules := contractCandidates(st, cutoff)
	run.Counts["contract_candidates"] = len(rules)
	if len(rules) == 0 {
		return nil, nil
	}
	sig := contractsSignature(rules)
	existingAll := s.Sorted(func(p *Pattern) bool {
		return (p.IsContract() || p.IsOpsRunbook()) && p.Lifecycle != Retired
	})
	if cutoff == "" && s.ContractsSig == sig && len(existingAll) > 0 {
		run.Counts["contracts_skipped_unchanged"]++
		return nil, nil
	}

	// Step 1: Deterministic ops_runbook diversion before any LLM call (guardrail-exempt entries are never diverted).
	var opsRules, universalRules []*entry.Entry
	for _, e := range rules {
		if !entry.IsGuardrailExempt(e) && (entry.ClassifyOpsRunbook(e) || hasProperNounOrOps(e.PayloadTexts()...)) {
			opsRules = append(opsRules, e)
		} else {
			universalRules = append(universalRules, e)
		}
	}
	run.Counts["contract_ops_diverted"] = len(opsRules)
	run.Counts["contract_universal_candidates"] = len(universalRules)

	var touched []string
	if len(opsRules) > 0 {
		touched = union(touched, syncOpsRunbookEntries(st, s, opsRules, cutoff, now, run)...)
	}

	// Step 2: Process remaining universal collaboration rules in small batches (<= contractBatchSize).
	for start := 0; start < len(universalRules); start += contractBatchSize {
		end := min(start+contractBatchSize, len(universalRules))
		batch := universalRules[start:end]
		run.Counts["contract_batches"]++

		in := contractInput{Lang: r.lang()}
		local := map[string]*entry.Entry{}
		for i, e := range batch {
			id := fmt.Sprintf("r%d", i+1)
			local[id] = e
			in.Rules = append(in.Rules, contractRuleInput{
				ID:        id,
				Facet:     string(e.Facet),
				Type:      e.Type,
				Text:      clip(e.Shown(), 180),
				Exception: clip(e.Exception, 140),
				Count:     e.Count,
				Hard:      entry.Hard(e),
				UserOwned: isUserOwned(e),
				Quotes:    itemQuotes(st, e, cutoff, 2),
			})
		}
		existing := s.Sorted(func(p *Pattern) bool { return p.IsContract() && p.Lifecycle != Retired })
		localP := map[string]*Pattern{}
		for i, p := range existing {
			if i >= synthExisting {
				break
			}
			pid := fmt.Sprintf("p%d", i+1)
			localP[pid] = p
			in.Existing = append(in.Existing, contractExistingInput{
				ID:        pid,
				Facet:     p.Facet,
				Polarity:  p.Polarity,
				Text:      clip(p.Text, 200),
				Exception: clip(p.Exception, 120),
			})
		}

		var out contractOutput
		err := r.call(ctx, run, "contracts", model.Medium, contractsScopedPrompt, contractsSchema, in, contractMaxTokens, &out)
		if errors.Is(err, model.ErrRefused) {
			run.Counts["contracts_refused"]++
			run.Notes = append(run.Notes, fmt.Sprintf("contracts: the model declined batch %d", run.Counts["contract_batches"]))
			continue
		}
		if err != nil {
			return touched, err
		}

		batchTouched := r.applyContractProposalsScoped(st, s, local, localP, out.Contracts, cutoff, now, r.lang(), run)
		touched = union(touched, batchTouched...)
	}

	if cutoff == "" {
		s.ContractsSig = sig
	}
	return touched, nil
}

// applyContractProposalsScoped writes the model's proposals under on. An
// existing live contract is not extended: its new members go to a suggestion.
// A new contract (or a retired one seen again) is counted by recountScoped and
// stays a candidate; the counter-example review decides whether it gets a
// promote suggestion. One diverted to an ops runbook is kept as the legacy rules
// keep runbooks.
func (r *Runner) applyContractProposalsScoped(st *store.State, s *State, local map[string]*entry.Entry, localP map[string]*Pattern,
	proposals []contractProposal, cutoff, now, lang string, run *Run) []string {
	used := map[string]bool{}
	for _, prop := range proposals {
		for _, cid := range prop.Conflicting {
			used[cid] = true
		}
	}
	var touched []string
	day := dayOfStamp(now)
	for _, prop := range proposals {
		var members []*entry.Entry
		for _, rid := range prop.Rules {
			e := local[rid]
			if e == nil || used[rid] || !e.Live() {
				continue
			}
			if len(members) > 0 && e.Facet != members[0].Facet {
				continue
			}
			members = append(members, e)
			used[rid] = true
		}
		text := strings.TrimSpace(prop.Text)
		if text == "" || len(members) == 0 {
			run.Counts["contract_dropped"]++
			continue
		}
		if norm.HasScriptContamination(text, lang) {
			run.Counts["script_contaminated"]++
			run.Counts["contract_dropped"]++
			continue
		}
		facet := string(members[0].Facet)
		var existing *Pattern
		if ext := localP[prop.Extends]; ext != nil && ext.Facet == facet {
			existing = ext
		}
		if existing == nil {
			id := patternID(facet, prop.Situation, prop.Choice, text)
			existing = s.Patterns[id]
		}
		var memberIDs, coveredIDs []string
		for _, e := range members {
			memberIDs = append(memberIDs, e.ID)
			if isUserOwned(e) {
				coveredIDs = append(coveredIDs, e.ID)
			}
		}
		if existing != nil && existing.Lifecycle != Retired && existing.Lifecycle != EraClosed {
			r.emit(run, "contract", st, periodicEmit{Pass: passOf(run), Period: run.Period, Day: day, TargetID: existing.ID,
				EvidenceIDs: union(slices.Clone(existing.EvidenceIDs), memberIDs...), Summary: "contract extension candidate",
				Action: "extend_contract", RelatedIDs: memberIDs, Reason: prop.Reason, SuggestBasis: memberIDs})
			continue
		}
		id := patternID(facet, prop.Situation, prop.Choice, text)
		created := now
		if existing != nil {
			id, created = existing.ID, existing.Created // a retired contract seen again
		}
		p := &Pattern{
			ID:          id,
			Facet:       facet,
			Kind:        KindContract,
			Lifecycle:   Candidate,
			Text:        text,
			Situation:   strings.TrimSpace(prop.Situation),
			Choice:      strings.TrimSpace(prop.Choice),
			Polarity:    normalizePolarity(prop.Polarity),
			Exception:   mergeExceptions("", prop.Exception, members),
			RuleType:    primaryRuleType(members),
			EvidenceIDs: memberIDs,
			CoveredIDs:  coveredIDs,
			Reason:      strings.TrimSpace(prop.Reason),
			Created:     created,
			UpdatedAt:   now,
		}
		sort.Strings(p.CoveredIDs)
		var exempt bool
		withEntryBasedExemption(p, func() { exempt = patternIsGuardrailExempt(st, p) })
		if !exempt && patternIsOpsRunbook(p) {
			p.Kind = KindOpsRunbook
			p.Hard = false
			run.Counts["contracts_diverted_ops"]++
		}
		recountScoped(st, p, cutoff)
		if p.IsOpsRunbook() && p.Gate == "" {
			if p.Exception != "" {
				p.Lifecycle = Scoped
			} else {
				p.Lifecycle = Core
			}
		} else {
			p.Lifecycle = Candidate
		}
		s.Patterns[id] = p
		if existing == nil {
			run.Counts["contracts_new"]++
		}
		touched = union(touched, p.ID)
		run.Counts["contracts_synced"]++
	}
	return touched
}
