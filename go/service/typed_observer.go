package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	watch "github.com/openabstractions/abstraction-watch/go"
	watchcursor "github.com/openabstractions/abstraction-watch/go/cursor"
)

type typedGoodSnapshot struct {
	snapshot wire.ReadResult
	at       time.Time
}

// Retain one latest good answer for each current visibility set, with bounded
// memory. Each reuse is authorized afresh. This is not revision history.
func (r *typedReceiver) typedVisibility(keys []string) (string, error) {
	decisions, err := r.decideKeys(keys)
	if err != nil {
		return "", err
	}
	return typedVisibilityOf(decisions, keys)
}

// typedVisibilityOf is the visibility one pass over keys decides: the
// catalogue, and for ObserveKeys the named keys the lookup supplies.
func typedVisibilityOf(decisions keyDecisions, keys []string) (string, error) {
	var granted []string
	var refused []wire.KeyRefusal
	for _, key := range keys {
		if decisions.admitted(key) {
			granted = append(granted, key)
		} else {
			refused = append(refused, wire.KeyRefusal{Key: key, Reason: wire.KeyRefusalReasonNotGranted, Refusal: policyRefusal(decisions[key], "abstraction.config/key.read")})
		}
	}
	return typedVisibilityFingerprint(granted, refused)
}

func typedVisibilityFingerprint(granted []string, refused []wire.KeyRefusal) (string, error) {
	sort.Strings(granted)
	sort.Slice(refused, func(i, j int) bool { return refused[i].Key < refused[j].Key })
	data, err := json.Marshal(struct {
		Granted []string
		Refused []wire.KeyRefusal
	}{granted, refused})
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

func typedSnapshotVisibility(snapshot wire.ReadResult) (string, error) {
	var granted []string
	for _, entry := range snapshot.Entries {
		granted = append(granted, entry.Key)
	}
	refused := append([]wire.KeyRefusal(nil), snapshot.Refused...)
	return typedVisibilityFingerprint(granted, refused)
}

// Cached records carry the authority of their actual contents. A snapshot
// fits when its contents, and the complete-catalogue authority needed by
// diagnostics, match visibility under decisions made after it was read.
func typedSnapshotFits(snapshot wire.ReadResult, visibility string, decisions keyDecisions, keys []string) bool {
	if decisions == nil {
		return false
	}
	actual, err := typedSnapshotVisibility(snapshot)
	if err != nil || actual != visibility {
		return false
	}
	for _, entry := range snapshot.Entries {
		if !decisions.admitted(entry.Key) {
			return false
		}
	}
	if len(snapshot.IgnoredFields) != 0 || snapshot.IgnoredOmitted != 0 {
		if len(snapshot.Entries) != len(keys) || len(snapshot.Refused) != 0 {
			return false
		}
	}
	current, err := typedVisibilityOf(decisions, keys)
	return err == nil && current == visibility
}

// Observe uses the existing native invalidation source and wait gate. The
// effective digest includes lock and pending metadata, without process values.
// Each probe decides the caller's keys twice, before and after its storage
// read, and the answer is checked once more before it leaves.
func (r *typedReceiver) Observe(cursor string, waitMS int64) (wire.ConfigObservationV2, error) {
	return r.observe(nil, cursor, waitMS)
}

// ObserveKeys is Observe for the named keys alone (CFG-W19). It reads and
// revisions the whole visible catalogue as Observe does, so the two share one
// cursor, and wakes only when a named key's entry or refusal differs from the
// snapshot the supplied cursor names. At the wait's end it answers unchanged
// with the current cursor.
func (r *typedReceiver) ObserveKeys(names []string, cursor string, waitMS int64) (wire.ConfigObservationV2, error) {
	if len(names) == 0 || len(names) > 64 {
		if err := r.authorize(); err != nil {
			return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Forbidden, Cursor: cursor, Refusal: boundaryRefusal()}, nil
		}
		return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Invalid, Cursor: cursor}, nil
	}
	named := map[string]bool{}
	for _, name := range names {
		named[name] = true
	}
	return r.observe(named, cursor, waitMS)
}

// observe answers Observe when named is nil and ObserveKeys otherwise.
func (r *typedReceiver) observe(named map[string]bool, cursor string, waitMS int64) (wire.ConfigObservationV2, error) {
	refuse := func(outcome string) (wire.ConfigObservationV2, error) {
		word, ok := wire.ParseObservationOutcomeV2(outcome)
		if !ok {
			panic("config: invalid observation outcome")
		}
		return wire.ConfigObservationV2{Outcome: word, Cursor: cursor}, nil
	}
	if err := r.authorize(); err != nil {
		return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Forbidden, Cursor: cursor, Refusal: boundaryRefusal()}, nil
	}
	if waitMS < 0 || waitMS > 30000 || len(cursor) > 512 || !utf8.ValidString(cursor) {
		return refuse("invalid")
	}
	o := &r.host.observation
	o.mu.Lock()
	configured := o.source != nil
	o.mu.Unlock()
	if !configured {
		return refuse("unsupported")
	}
	if !r.host.startObservation() {
		return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Failed, Cursor: cursor, Cause: "notification_source_failed"}, nil
	}
	// keys is the catalogue, followed for ObserveKeys by the named keys the
	// lookup supplies when the call starts. The visibility and the cursor
	// bind that set.
	keys := catalogueKeys()
	if named != nil {
		var extra []string
		for name := range named {
			extra = append(extra, name)
		}
		// Only names the caller may read are looked up (decideThenLookUp).
		decided, policyErr := r.decideKeys(extra)
		if policyErr != nil {
			return refuse("unavailable")
		}
		var admitted []string
		for _, name := range extra {
			if decided.admitted(name) {
				admitted = append(admitted, name)
			}
		}
		known := r.host.knownKeys(r.ctx, admitted)
		sort.Strings(extra)
		for _, name := range extra {
			if known[name] && !slices.Contains(keys, name) {
				keys = append(keys, name)
			}
		}
	}
	known := map[string]bool{}
	for _, key := range keys {
		known[key] = true
	}
	visibility, err := r.typedVisibility(keys)
	if err != nil {
		return refuse("unavailable")
	}
	scope := sha256.Sum256([]byte("abstraction.config/observer@2:" + visibility))
	codec := watchcursor.Codec{Separator: ":", Scoped: true}
	binding := watchcursor.Envelope{Epoch: o.epoch, Scope: hex.EncodeToString(scope[:])}
	prior := ""
	if cursor != "" {
		envelope, ok := codec.Parse(cursor)
		if !ok || !envelope.Hex(16, 32, 32) {
			return refuse("invalid")
		}
		if !envelope.Bound(binding.Epoch, binding.Scope) {
			return refuse("gap")
		}
		prior = envelope.Payload
	}
	var answer wire.ConfigObservationV2
	answered := ""
	// current is the latest cursor whose named keys equal the prior
	// snapshot's; ObserveKeys answers it at the wait's end.
	current := cursor
	waiting := r.call.WaitContext()
	if r.parked {
		// The parked wait ends on a change or when the caller's session
		// closes; the retained call owns any physical deadline.
		waiting = watch.WithParkedWait(waiting, time.Time{})
	}
	outcome, err := o.gate.Wait(waiting, time.Duration(waitMS)*time.Millisecond, watch.Probe{
		Read: func() (bool, error) {
			pre, policyErr := r.decideKeys(keys)
			if policyErr != nil {
				answer, _ = refuse("unavailable")
				return true, nil
			}
			if current, err := typedVisibilityOf(pre, keys); err != nil || current != visibility {
				answer, _ = refuse("gap")
				return true, nil
			}
			snapshot, post := r.readDecided(keys, known, pre, true)
			data, err := wire.ToJSON(snapshot)
			if err != nil {
				answer, _ = refuse("unavailable")
				return true, nil
			}
			hash := sha256.Sum256(data)
			nextEnvelope := binding
			nextEnvelope.Payload = hex.EncodeToString(hash[:])
			next := codec.Encode(nextEnvelope)
			if snapshot.Outcome != wire.ReadOutcomeRead {
				answer = typedObservationRefusal(snapshot, next)
				if snapshot.Outcome == wire.ReadOutcomeUnavailable {
					o.mu.Lock()
					good, found := o.typedGood[visibility]
					o.mu.Unlock()
					if found {
						if now, err := r.decideKeys(keys); err == nil && typedSnapshotFits(good.snapshot, visibility, now, keys) {
							age := time.Since(good.at).Milliseconds()
							answer.Snapshot, answer.AgeMs = &good.snapshot, &age
						}
					}
				}
				return next != cursor, nil
			}
			if !typedSnapshotFits(snapshot, visibility, post, keys) {
				answer, _ = refuse("gap")
				return true, nil
			}
			var changedNamed []string
			if named != nil {
				var known bool
				changedNamed, known = r.host.typedNamedChanges(visibility, prior, nextEnvelope.Payload, snapshot, named)
				if known && len(changedNamed) == 0 {
					current = next
					return false, nil
				}
			}
			o.mu.Lock()
			if o.typedGood == nil {
				o.typedGood = map[string]typedGoodSnapshot{}
			}
			if _, exists := o.typedGood[visibility]; !exists && len(o.typedGood) >= 64 {
				for key := range o.typedGood {
					delete(o.typedGood, key)
					break
				}
			}
			o.typedGood[visibility] = typedGoodSnapshot{snapshot, time.Now()}
			o.mu.Unlock()
			answer = wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Changed, Cursor: next, Snapshot: &snapshot, Changed: changedNamed}
			answered = nextEnvelope.Payload
			return named != nil || next != cursor, nil
		}, Recheck: r.authorize,
	})
	if err != nil {
		if r.authorize() != nil {
			return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Forbidden, Cursor: cursor, Refusal: boundaryRefusal()}, nil
		}
		return wire.ConfigObservationV2{}, err
	}
	if err := r.authorize(); err != nil {
		return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Forbidden, Cursor: cursor, Refusal: boundaryRefusal()}, nil
	}
	final, policyErr := r.decideKeys(keys)
	if policyErr != nil {
		return refuse("unavailable")
	}
	if current, err := typedVisibilityOf(final, keys); err != nil || current != visibility {
		return refuse("gap")
	}
	if answer.Snapshot != nil && !typedSnapshotFits(*answer.Snapshot, visibility, final, keys) {
		return refuse("gap")
	}
	switch outcome {
	case watch.Answered:
		if named != nil {
			return namedObservation(answer, named), nil
		}
		if answer.Outcome == wire.ObservationOutcomeV2Changed && answer.Snapshot != nil {
			answer.Changed = r.host.typedChangedKeys(visibility, prior, answered, *answer.Snapshot)
		}
		return answer, nil
	case watch.Unchanged:
		if answer.Outcome == wire.ObservationOutcomeV2Unavailable {
			if named != nil {
				return namedObservation(answer, named), nil
			}
			return answer, nil
		}
		if named != nil {
			return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Unchanged, Cursor: current}, nil
		}
		return refuse("unchanged")
	case watch.Failed:
		return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Failed, Cursor: cursor, Cause: "notification_source_failed"}, nil
	default:
		return refuse("unavailable")
	}
}

func typedObservationRefusal(snapshot wire.ReadResult, cursor string) wire.ConfigObservationV2 {
	word, ok := wire.ParseObservationOutcomeV2(snapshot.Outcome.String())
	if !ok {
		word = wire.ObservationOutcomeV2Failed
	}
	answer := wire.ConfigObservationV2{Outcome: word, Cursor: cursor, Problem: snapshot.Problem, Refusal: snapshot.Refusal}
	if snapshot.Outcome == wire.ReadOutcomeCorrupt {
		answer.CorruptOffset, answer.CorruptSource = snapshot.CorruptOffset, snapshot.CorruptSource
	}
	return answer
}

// typedKeysKept bounds the per-key digests kept for naming changed keys.
const typedKeysKept = 64

// typedChangedKeys names the keys whose entry or refusal differs between the
// snapshot the caller's cursor payload named and snapshot, which answered
// payload. It keeps snapshot's digests for the next call. Nil means the prior
// snapshot is unknown, and the caller treats every key as changed.
func (h *Host) typedChangedKeys(visibility, prior, payload string, snapshot wire.ReadResult) []string {
	after := typedKeyDigests(snapshot)
	o := &h.observation
	o.mu.Lock()
	before, known := o.typedKeys[visibility+":"+prior]
	rememberTypedKeys(o, visibility+":"+payload, after)
	o.mu.Unlock()
	if prior == "" || !known {
		return nil
	}
	var changed []string
	for key, digest := range after {
		if before[key] != digest {
			changed = append(changed, key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			changed = append(changed, key)
		}
	}
	sort.Strings(changed)
	return changed
}

// typedNamedChanges names the keys of named whose entry or refusal differs
// between the snapshot the prior cursor payload named and snapshot, which
// payload names, and keeps snapshot's digests for the next call of either
// method. known is false when the prior snapshot is unknown, and every named
// key then counts as changed.
func (h *Host) typedNamedChanges(visibility, prior, payload string, snapshot wire.ReadResult, named map[string]bool) (changed []string, known bool) {
	after := typedKeyDigests(snapshot)
	o := &h.observation
	o.mu.Lock()
	before, known := o.typedKeys[visibility+":"+prior]
	rememberTypedKeys(o, visibility+":"+payload, after)
	o.mu.Unlock()
	if prior == "" || !known {
		return nil, false
	}
	for key := range named {
		if before[key] != after[key] {
			changed = append(changed, key)
		}
	}
	sort.Strings(changed)
	return changed, true
}

// rememberTypedKeys keeps digests under key, within typedKeysKept. The
// caller holds o.mu.
func rememberTypedKeys(o *observationState, key string, digests map[string]string) {
	if o.typedKeys == nil {
		o.typedKeys = map[string]map[string]string{}
	}
	if _, exists := o.typedKeys[key]; !exists && len(o.typedKeys) >= typedKeysKept {
		for old := range o.typedKeys {
			delete(o.typedKeys, old)
			break
		}
	}
	o.typedKeys[key] = digests
}

// namedObservation narrows an observation to the named keys: its snapshot
// holds their entries and refusals alone, a name that neither the catalogue
// nor the lookup supplies reads as unknown_key, and changed keeps only named
// keys.
func namedObservation(answer wire.ConfigObservationV2, named map[string]bool) wire.ConfigObservationV2 {
	if answer.Snapshot != nil {
		whole := *answer.Snapshot
		narrowed := whole
		narrowed.Entries = []wire.Entry{}
		narrowed.Refused = nil
		narrowed.IgnoredFields, narrowed.IgnoredOmitted = nil, 0
		seen := map[string]bool{}
		for _, entry := range whole.Entries {
			if named[entry.Key] {
				narrowed.Entries = append(narrowed.Entries, entry)
				seen[entry.Key] = true
			}
		}
		for _, refused := range whole.Refused {
			if named[refused.Key] {
				narrowed.Refused = append(narrowed.Refused, refused)
				seen[refused.Key] = true
			}
		}
		catalogue := map[string]bool{}
		for _, key := range catalogueKeys() {
			catalogue[key] = true
		}
		var unknown []string
		for key := range named {
			if !seen[key] && !catalogue[key] {
				unknown = append(unknown, key)
			}
		}
		sort.Strings(unknown)
		for _, key := range unknown {
			narrowed.Refused = append(narrowed.Refused, wire.KeyRefusal{Key: key, Reason: wire.KeyRefusalReasonUnknownKey})
		}
		answer.Snapshot = &narrowed
	}
	var changed []string
	for _, key := range answer.Changed {
		if named[key] {
			changed = append(changed, key)
		}
	}
	answer.Changed = changed
	return answer
}

// typedKeyDigests digests each key's entry or refusal as the caller sees it.
func typedKeyDigests(snapshot wire.ReadResult) map[string]string {
	out := map[string]string{}
	add := func(key, kind string, record any) {
		data, err := wire.ToJSON(record)
		if err != nil {
			data = []byte(err.Error())
		}
		sum := sha256.Sum256(append([]byte(kind+":"), data...))
		out[key] = hex.EncodeToString(sum[:])
	}
	for _, entry := range snapshot.Entries {
		add(entry.Key, "entry", entry)
	}
	for _, refused := range snapshot.Refused {
		add(refused.Key, "refused", refused)
	}
	return out
}
