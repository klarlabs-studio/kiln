// Package proofstatement reads a source proof delivered as a signed
// statement (ADR 0022): a DSSE envelope holding an in-toto statement with
// the predicate https://warden.klarlabs.de/provenance/v2. It needs no
// producer's program, only the note's bytes, the pinned keys and git's
// history. It is written from the published format and held to the
// producer's shared test vectors; it may refuse more than the producer,
// never less.
package proofstatement

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// Question is what a reader asks of a note and knows by itself.
type Question struct {
	// Commit and Tree are the full ids of the commit asked about and of the
	// tree git says it has.
	Commit, Tree string
	// Keys are the pinned signers, base64 ed25519 public keys.
	Keys []string
	// KeyFingerprints pin signers by fingerprint where the whole key is not
	// at hand: the first 8 bytes of the SHA-256 of the raw public key, in
	// lowercase hex. The key itself is then the one the statement names.
	// Pin the whole key where you can.
	KeyFingerprints []string
	// RetiredKeys are retired signers, each with whether git's history lets
	// it vouch for Commit (Covers).
	RetiredKeys []RetiredKey
	// Now is the reader's clock; MaxAge, when set, how old a run may be.
	Now    time.Time
	MaxAge time.Duration
	// RequiredSteps must have passed; with ExecutedOnly, also executed
	// rather than cached or predicted.
	RequiredSteps []string
	ExecutedOnly  bool
	// PolicyDigest, Repository and ReferenceCommit are pinned when set.
	PolicyDigest    string
	Repository      string
	ReferenceCommit string
	// CanonicalRepository compares repositories by identity
	// (RepositoryIdentity) instead of byte for byte: Repository is then
	// already an identity, and a statement must name a repository.
	CanonicalRepository bool
	// Source answers, from git, the tree of a commit a re-attested note
	// carries its proof from, and whether this clone has that commit. Nil
	// means the reader has no repository to ask, and a re-attested note is
	// refused for its kind, as the format allows.
	Source func(commit string) (tree string, ok bool)
}

// RetiredKey is a retired signer, and whether git's history lets it vouch
// for the commit asked about.
type RetiredKey struct {
	// Key is the retired signer, or Fingerprint pins it by fingerprint
	// (KILN_RETIRED_KEYS), as Question.KeyFingerprints does.
	Key, Fingerprint string
	Covers           bool
	// Unknown is a retired key whose history could not be told: a
	// statement it signed is undecided, never refused for its signer.
	Unknown bool
}

// Verdict is the answer: accepted, or the reason it was refused.
type Verdict struct {
	Accepted bool
	Reason   string
	// Detail says more about a refusal where the reason alone doesn't
	// tell the operator what to do.
	Detail string
	// CountsFrom is, for a refusal for the future, the first moment the
	// statement can count: its run's end less the clock skew allowed.
	CountsFrom time.Time
	// Undecided is a refusal the reader could not make for certain: a
	// retired signer whose history could not be told, or a repository it
	// could not take apart. Not the statement's verdict.
	Undecided bool
}

// The reasons, the format's closed list.
const (
	ReasonEnvelope      = "envelope"
	ReasonPayloadType   = "payload-type"
	ReasonUnsigned      = "unsigned"
	ReasonSigner        = "signer"
	ReasonRetiredSigner = "retired-signer"
	ReasonPredicateType = "predicate-type"
	ReasonSchema        = "schema"
	ReasonCommit        = "commit"
	ReasonTree          = "tree"
	ReasonKind          = "kind"
	ReasonScope         = "scope"
	ReasonNotRechecked  = "not-rechecked"
	ReasonRequiredStep  = "required-step"
	ReasonPolicy        = "policy"
	ReasonRepository    = "repository"
	ReasonReference     = "reference"
	ReasonFuture        = "future"
	ReasonTooOld        = "too-old"
)

// Reasons are all of them.
var Reasons = []string{
	ReasonEnvelope, ReasonPayloadType, ReasonUnsigned, ReasonSigner, ReasonRetiredSigner,
	ReasonPredicateType, ReasonSchema, ReasonCommit, ReasonTree, ReasonKind, ReasonScope,
	ReasonNotRechecked, ReasonRequiredStep, ReasonPolicy, ReasonRepository, ReasonReference,
	ReasonFuture, ReasonTooOld,
}

const (
	payloadType   = "application/vnd.in-toto+json"
	predicateType = "https://warden.klarlabs.de/provenance/v2"
	// clockSkew is how far in the future a run may end: the signer's clock
	// against the reader's.
	clockSkew = 5 * time.Minute
)

var loaded, loadErr = loadSchema(provenanceV2Schema)

func refuse(reason string) Verdict { return Verdict{Reason: reason} }

// Check judges note against q, in the format's order, and refuses at the
// first check that fails. The statement is read only once a pinned key's
// signature over it holds.
func Check(note []byte, q Question) Verdict {
	return check(note, q, false)
}

// check is Check; original says note is the original inside a re-attested
// note, which must itself be a gate's note.
func check(note []byte, q Question, original bool) Verdict {
	env, payload, reason := openEnvelope(note)
	if reason != "" {
		return refuse(reason)
	}
	held, reason, unknown := signedBy(env, payload, q)
	if reason != "" {
		v := refuse(reason)
		v.Undecided = len(unknown) > 0
		return v
	}
	st, reason := readStatement(payload)
	if reason != "" {
		return refuse(reason)
	}
	if !namesAHeldKey(st.Predicate.Signer.PublicKey, held) {
		v := refuse(ReasonSigner)
		// It names a retired signer whose history could not be told: not
		// decided, whatever other key's signature holds beside it.
		v.Undecided = namesAHeldKey(st.Predicate.Signer.PublicKey, unknown)
		return v
	}
	if st.Predicate.Kind == "reattested" && !original {
		return reattested(st, q)
	}
	return judge(st, q)
}

// envelope is a DSSE envelope as the format allows it.
type envelope struct {
	payloadType string
	signatures  [][]byte
}

// strictBase64 decodes standard base64 only in its one canonical form. Go's
// decoder skips line breaks even in strict mode, so the text must also be
// exactly what encoding the bytes again gives: no line break, no other
// skipped byte, padding as written by an encoder.
func strictBase64(s string) ([]byte, bool) {
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(b) != s {
		return nil, false
	}
	return b, true
}

func openEnvelope(note []byte) (envelope, []byte, string) {
	fail := func(reason string) (envelope, []byte, string) { return envelope{}, nil, reason }
	if len(note) > maxNoteSize {
		return fail(ReasonEnvelope)
	}
	v, err := decodeStrict(note)
	if err != nil {
		return fail(ReasonEnvelope)
	}
	obj, ok := v.(map[string]any)
	if !ok || len(obj) != 3 {
		return fail(ReasonEnvelope)
	}
	pt, okType := obj["payloadType"].(string)
	text, okPayload := obj["payload"].(string)
	sigs, okSigs := obj["signatures"].([]any)
	switch {
	case !okType || !okPayload || !okSigs:
		return fail(ReasonEnvelope)
	case pt != payloadType:
		return fail(ReasonPayloadType)
	case len(sigs) == 0:
		return fail(ReasonUnsigned)
	}
	payload, ok := strictBase64(text)
	if !ok {
		return fail(ReasonEnvelope)
	}
	env := envelope{payloadType: pt}
	for _, s := range sigs {
		raw, ok := signatureOf(s)
		if !ok {
			return fail(ReasonEnvelope)
		}
		env.signatures = append(env.signatures, raw)
	}
	return env, payload, ""
}

// signatureOf reads one signature: an object with sig and at most a keyid,
// both text, sig in canonical base64.
func signatureOf(s any) ([]byte, bool) {
	sig, ok := s.(map[string]any)
	if !ok {
		return nil, false
	}
	text, ok := sig["sig"].(string)
	if !ok {
		return nil, false
	}
	for k, kv := range sig {
		if _, isText := kv.(string); !isText || (k != "sig" && k != "keyid") {
			return nil, false
		}
	}
	return strictBase64(text)
}

// pae is DSSE's pre-authentication encoding.
func pae(typ string, payload []byte) []byte {
	return fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(typ), typ, len(payload), payload)
}

// holds reports whether one of env's signatures is key's over payload. The
// key itself is matched; keyid is never read.
func holds(key string, env envelope, payload []byte) bool {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return false
	}
	msg := pae(env.payloadType, payload)
	for _, sig := range env.signatures {
		if ed25519.Verify(ed25519.PublicKey(raw), msg, sig) {
			return true
		}
	}
	return false
}

// signedBy returns the keys whose signature over payload holds and that
// may vouch for the commit: pinned keys, and retired keys git's history
// lets vouch for it.
//
// unknown are the retired keys whose signature holds and whose own history
// could not be told (RetiredKey.Unknown): only such a signer leaves a
// refusal undecided, another retired key's never does.
func signedBy(env envelope, payload []byte, q Question) (keys []string, reason string, unknown []string) {
	var held []string
	for _, k := range q.Keys {
		if holds(k, env, payload) {
			held = append(held, k)
		}
	}
	if len(q.KeyFingerprints) > 0 {
		if k, ok := namedKeyPinnedBy(payload, q.KeyFingerprints); ok && holds(k, env, payload) {
			held = append(held, k)
		}
	}
	retiredSigned := false
	for _, rk := range q.RetiredKeys {
		if rk.Key == "" && rk.Fingerprint != "" {
			named, ok := namedKeyPinnedBy(payload, []string{rk.Fingerprint})
			if !ok {
				continue
			}
			rk.Key = named
		}
		if holds(rk.Key, env, payload) {
			retiredSigned = true
			switch {
			case rk.Covers:
				held = append(held, rk.Key)
			case rk.Unknown:
				unknown = append(unknown, rk.Key)
			}
		}
	}
	switch {
	case len(held) > 0:
		return held, "", unknown
	case retiredSigned:
		return nil, ReasonRetiredSigner, unknown
	}
	return nil, ReasonSigner, nil
}

// namedKeyPinnedBy reads the one field a fingerprint pin needs before the
// signature is checked, predicate.signer.publicKey, under the same limits
// as the whole payload, and returns that key when it is canonical base64
// and its fingerprint is pinned; holds then refuses any but an ed25519
// key. Nothing else in the payload is read before a signature holds.
func namedKeyPinnedBy(payload []byte, pins []string) (string, bool) {
	v, err := decodeStrict(payload)
	if err != nil {
		return "", false
	}
	st, _ := v.(map[string]any)
	pred, _ := st["predicate"].(map[string]any)
	signer, _ := pred["signer"].(map[string]any)
	named, _ := signer["publicKey"].(string)
	raw, ok := strictBase64(named)
	if !ok {
		return "", false
	}
	sum := sha256.Sum256(raw)
	if !slices.Contains(pins, hex.EncodeToString(sum[:8])) {
		return "", false
	}
	return named, true
}

// namesAHeldKey reports whether the statement's own signer, in canonical
// base64, is one of the keys whose signature holds. A statement that names
// one key and is signed by another, even another pinned one, says something
// false about itself.
func namesAHeldKey(named string, held []string) bool {
	raw, ok := strictBase64(named)
	if !ok {
		return false
	}
	for _, k := range held {
		if pinned, err := base64.StdEncoding.DecodeString(k); err == nil && bytes.Equal(raw, pinned) {
			return true
		}
	}
	return false
}

// step is one step as the statement records it.
type step struct {
	Name         string `json:"name"`
	Result       string `json:"result"`
	Outcome      string `json:"outcome"`
	NotRechecked bool   `json:"notRechecked"`
}

// statement is what the checks read, once the schema has held.
type statement struct {
	Subject []struct {
		Digest struct {
			GitCommit string `json:"gitCommit"`
		} `json:"digest"`
	} `json:"subject"`
	Predicate struct {
		Kind  string `json:"kind"`
		Tree  string `json:"tree"`
		Scope struct {
			Kind string `json:"kind"`
		} `json:"scope"`
		Steps  []step `json:"steps"`
		Policy struct {
			Digest string `json:"digest"`
		} `json:"policy"`
		Reference *struct {
			Commit        string   `json:"commit"`
			RequiredSteps []string `json:"requiredSteps"`
		} `json:"reference"`
		Repository string `json:"repository"`
		Reattested *struct {
			From     string          `json:"from"`
			Original json.RawMessage `json:"original"`
		} `json:"reattested"`
		StartedAt  string `json:"startedAt"`
		FinishedAt string `json:"finishedAt"`
		Signer     struct {
			Algorithm string `json:"algorithm"`
			PublicKey string `json:"publicKey"`
		} `json:"signer"`
	} `json:"predicate"`
}

func readStatement(payload []byte) (statement, string) {
	v, err := decodeStrict(payload)
	if err != nil {
		return statement{}, ReasonSchema
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return statement{}, ReasonSchema
	}
	if obj["predicateType"] != predicateType {
		return statement{}, ReasonPredicateType
	}
	if loadErr != nil || !loaded.valid(v, loaded.root) {
		return statement{}, ReasonSchema
	}
	var st statement
	if err := json.Unmarshal(payload, &st); err != nil {
		return statement{}, ReasonSchema
	}
	names := map[string]bool{}
	for _, s := range st.Predicate.Steps {
		if names[s.Name] {
			return statement{}, ReasonSchema
		}
		names[s.Name] = true
	}
	if st.Predicate.Signer.Algorithm != "ed25519" {
		return statement{}, ReasonSigner
	}
	return st, ""
}

// passed are the steps that count for a requirement: passed, not advisory,
// and executed, or with executedOnly false also cached or predicted.
func passed(steps []step, executedOnly bool) map[string]bool {
	out := map[string]bool{}
	for _, s := range steps {
		counts := s.Outcome == "executed" || (!executedOnly && (s.Outcome == "cached" || s.Outcome == "predicted"))
		if s.Result == "pass" && counts {
			out[s.Name] = true
		}
	}
	return out
}

func judge(st statement, q Question) Verdict {
	p := st.Predicate
	switch {
	case st.Subject[0].Digest.GitCommit != q.Commit:
		return refuse(ReasonCommit)
	case p.Tree != q.Tree:
		return refuse(ReasonTree)
	case p.Kind != "gate":
		return refuse(ReasonKind)
	case p.Scope.Kind != "full":
		return refuse(ReasonScope)
	}
	for _, s := range p.Steps {
		if s.NotRechecked {
			return refuse(ReasonNotRechecked)
		}
	}
	good := passed(p.Steps, q.ExecutedOnly)
	for _, name := range q.RequiredSteps {
		if !good[name] {
			return refuse(ReasonRequiredStep)
		}
	}
	if q.PolicyDigest != "" && q.PolicyDigest != p.Policy.Digest {
		return refuse(ReasonPolicy)
	}
	if v, refused := judgeRepository(p.Repository, q); refused {
		return v
	}
	if q.ReferenceCommit != "" {
		if reason := reference(p.Reference, p.Steps, q.ReferenceCommit); reason != "" {
			return refuse(reason)
		}
	}
	start, errStart := time.Parse(time.RFC3339Nano, p.StartedAt)
	end, errEnd := time.Parse(time.RFC3339Nano, p.FinishedAt)
	switch {
	case errStart != nil || errEnd != nil || end.Before(start):
		return refuse(ReasonSchema)
	case end.After(q.Now.Add(clockSkew)):
		v := refuse(ReasonFuture)
		v.CountsFrom = end.Add(-clockSkew)
		return v
	case q.MaxAge > 0 && q.Now.Sub(end) > q.MaxAge:
		return refuse(ReasonTooOld)
	}
	return Verdict{Accepted: true}
}

// AttestedRef is where the producer keeps, at the remote, a commit whose
// proof a re-attested note carries over: a squash merge leaves it on no
// branch, so a fresh clone lacks it.
const AttestedRef = "refs/warden/attested/"

// reattested judges a re-attested note as far as kiln reads one: its
// commit and tree, then the original it carries, checked by itself as a
// gate's note by the pinned keys, for a source commit this clone has and
// the tree git gives it. Without that commit the tree is only what the
// note says. kiln accepts no re-attested note (ADR 0022): the rest of the
// rules need the producer's policy at the commit.
func reattested(st statement, q Question) Verdict {
	p := st.Predicate
	switch {
	case st.Subject[0].Digest.GitCommit != q.Commit:
		return refuse(ReasonCommit)
	case p.Tree != q.Tree:
		return refuse(ReasonTree)
	case q.Source == nil:
		return refuse(ReasonKind)
	case p.Reattested == nil || len(p.Reattested.Original) == 0:
		return refuse(ReasonSchema)
	}
	from := p.Reattested.From
	tree, ok := q.Source(from)
	if !ok {
		return Verdict{Reason: ReasonTree, Detail: fmt.Sprintf(
			"the proof was re-attested from commit %s, which this clone doesn't have; fetch it with: git fetch origin %s%s",
			from, AttestedRef, from)}
	}
	orig := q
	orig.Commit, orig.Tree = from, tree
	// A retired key's cover was worked out for the commit asked about,
	// not for the source.
	orig.RetiredKeys = nil
	if v := check(p.Reattested.Original, orig, true); !v.Accepted {
		return v
	}
	if tree != p.Tree {
		return refuse(ReasonTree)
	}
	return Verdict{Reason: ReasonKind, Detail: "kiln accepts no re-attested proof yet: its original holds, but the rest of the rules need the producer's policy"}
}

// reference checks the producer's comparison with a target branch's policy:
// it names the commit asked for, and every step that policy requires counts.
func reference(r *struct {
	Commit        string   `json:"commit"`
	RequiredSteps []string `json:"requiredSteps"`
}, steps []step, commit string,
) string {
	if r == nil || r.Commit != commit {
		return ReasonReference
	}
	good := passed(steps, false)
	for _, name := range r.RequiredSteps {
		if !good[name] {
			return ReasonReference
		}
	}
	return ""
}

// Covers reports whether git's history lets a retired key whose last signed
// commit is last vouch for commit: commit is last or one of its ancestors,
// through every parent. A last commit the history doesn't hold covers
// nothing.
func Covers(parents map[string][]string, last, commit string) bool {
	if _, known := parents[last]; !known {
		return false
	}
	seen := map[string]bool{}
	todo := []string{last}
	for len(todo) > 0 {
		c := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[c] {
			continue
		}
		seen[c] = true
		todo = append(todo, parents[c]...)
	}
	return seen[commit]
}

// judgeRepository pins the statement's repository: byte for byte, or with
// CanonicalRepository by identity, where a statement must name one and a
// form RepositoryIdentity can't take apart is undecided, never a match.
func judgeRepository(stated string, q Question) (Verdict, bool) {
	switch {
	case q.CanonicalRepository && stated == "":
		return Verdict{Reason: ReasonRepository, Detail: "the statement names no repository"}, true
	case q.CanonicalRepository:
		got, ok := RepositoryIdentity(stated)
		switch {
		case !ok:
			return Verdict{Reason: ReasonRepository, Undecided: true,
				Detail: "the statement's repository can't be taken apart as a host and a path"}, true
		case got != q.Repository:
			return Verdict{Reason: ReasonRepository, Detail: "the statement names " + got + ", the box " + q.Repository}, true
		}
	case q.Repository != "" && q.Repository != stated:
		return refuse(ReasonRepository), true
	}
	return Verdict{}, false
}
