// Package service implements 3-level concurrent Git repo scanning, zero-alloc streaming
// `git log --topo-order -z` pipe parsing into pointer-free `CommitArena` tables, and read-only snapshots/diffs.
package service

import (
	"bytes"
	"io"
	"strings"

	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/sdk/go/arena"
)

// GitLogFormatZ separates 9 fields with 0x1F (Unit Separator) and terminates each commit with `-z` (0x00):
//
//	0: %H  (full hash)
//	1: %h  (short hash)
//	2: %P  (space-separated parent hashes)
//	3: %an (author name)
//	4: %ae (author email)
//	5: %at (author unix seconds)
//	6: %D  (ref names, unwrapped)
//	7: %s  (subject)
//	8: %b  (body)
const GitLogFormatZ = "%H%x1f%h%x1f%P%x1f%an%x1f%ae%x1f%at%x1f%D%x1f%s%x1f%b"

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

// FlatCommit is an 80-byte 100% pointer-free value struct (verified at runtime by `arena.FlatTable`).
// Holding 200,000 commits takes 16 MB with ZERO Go GC pointer scan overhead!
type FlatCommit struct {
	HashRef     arena.StringRef
	ShortRef    arena.StringRef
	ParentsRef  arena.StringRef
	AuthorRef   arena.StringRef
	EmailRef    arena.StringRef
	DecorateRef arena.StringRef
	SubjectRef  arena.StringRef
	BodyRef     arena.StringRef
	AtUnixMs    int64
	AuthorKind  uint8
	_pad        [7]uint8
}

func hashHex64(b []byte) uint64 {
	h := fnvOffset64
	for i := 0; i < len(b); i++ {
		h ^= uint64(b[i])
		h *= fnvPrime64
	}
	return h
}

func parseInt64Ascii(b []byte) int64 {
	var v int64
	neg := false
	i := 0
	if len(b) > 0 && b[0] == '-' {
		neg = true
		i = 1
	}
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			break
		}
		v = v*10 + int64(c-'0')
	}
	if neg {
		return -v
	}
	return v
}

func classifyAuthorBytes(name, email []byte) uint8 {
	// 2 = AGENT, 1 = HUMAN
	if containsFoldASCII(name, "claude") || containsFoldASCII(name, "gemini") ||
		containsFoldASCII(name, "antigravity") || containsFoldASCII(name, "vantaloom") ||
		containsFoldASCII(name, "[bot]") || containsFoldASCII(email, "bot@") ||
		containsFoldASCII(email, "noreply@anthropic") || containsFoldASCII(email, "vantaloom") {
		return uint8(gitv1.GitAuthorKind_GIT_AUTHOR_KIND_AGENT)
	}
	return uint8(gitv1.GitAuthorKind_GIT_AUTHOR_KIND_HUMAN)
}

func containsFoldASCII(haystack []byte, needleLower string) bool {
	n := len(needleLower)
	if len(haystack) < n {
		return false
	}
	for i := 0; i <= len(haystack)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			ch := haystack[i+j]
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			if ch != needleLower[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// CommitArena holds a repository's entire topological commit graph in pointer-free memory.
type CommitArena struct {
	headSig string
	commits *arena.FlatTable[FlatCommit]
	strings *arena.ByteArena
	byHash  map[uint64]uint32
}

// StreamParseGitLogToArena streams NUL-terminated `git log --format=GitLogFormatZ -z` records from `r`
// into a pointer-free `CommitArena` using a fixed 64 KiB read buffer and zero per-commit heap allocations!
func StreamParseGitLogToArena(r io.Reader, headSig string, capacityHint int) (*CommitArena, error) {
	if capacityHint <= 0 {
		capacityHint = 512
	}
	commits := arena.NewFlatTable[FlatCommit](capacityHint)
	strArena := arena.NewByteArena(capacityHint * 160)
	byHash := make(map[uint64]uint32, capacityHint)

	readBuf := make([]byte, 64*1024)
	var carry []byte

	processRecord := func(rec []byte) {
		// Trim optional leading newline git occasionally emits between records
		for len(rec) > 0 && (rec[0] == '\n' || rec[0] == '\r') {
			rec = rec[1:]
		}
		if len(rec) == 0 {
			return
		}
		rec = validUTF8(rec)
		var fields [9][]byte
		fieldIdx := 0
		start := 0
		for i := 0; i < len(rec) && fieldIdx < 8; i++ {
			if rec[i] == 0x1F {
				fields[fieldIdx] = rec[start:i]
				fieldIdx++
				start = i + 1
			}
		}
		if fieldIdx < 8 {
			return
		}
		fields[8] = bytes.TrimRight(rec[start:], "\r\n ")

		hashBytes := fields[0]
		if len(hashBytes) == 0 {
			return
		}
		sec := parseInt64Ascii(fields[5])
		bodyNorm, _ := arena.NormalizeLFBytes(fields[8])
		subjNorm, _ := arena.NormalizeLFBytes(fields[7])

		idx := commits.Push(FlatCommit{
			HashRef:     strArena.AppendBytes(hashBytes),
			ShortRef:    strArena.AppendBytes(fields[1]),
			ParentsRef:  strArena.AppendBytes(fields[2]),
			AuthorRef:   strArena.AppendBytes(fields[3]),
			EmailRef:    strArena.AppendBytes(fields[4]),
			DecorateRef: strArena.AppendBytes(fields[6]),
			SubjectRef:  strArena.AppendBytes(subjNorm),
			BodyRef:     strArena.AppendBytes(bodyNorm),
			AtUnixMs:    sec * 1000,
			AuthorKind:  classifyAuthorBytes(fields[3], fields[4]),
		})
		byHash[hashHex64(hashBytes)] = idx
	}

	for {
		n, err := r.Read(readBuf)
		if n > 0 {
			chunk := readBuf[:n]
			if len(carry) > 0 {
				if nul := bytes.IndexByte(chunk, 0); nul >= 0 {
					carry = append(carry, chunk[:nul]...)
					processRecord(carry)
					carry = carry[:0]
					chunk = chunk[nul+1:]
				} else {
					carry = append(carry, chunk...)
					chunk = nil
				}
			}
			for len(chunk) > 0 {
				nul := bytes.IndexByte(chunk, 0)
				if nul < 0 {
					carry = append(carry, chunk...)
					break
				}
				processRecord(chunk[:nul])
				chunk = chunk[nul+1:]
			}
		}
		if err != nil {
			if err == io.EOF {
				if len(carry) > 0 {
					processRecord(carry)
				}
				break
			}
			return nil, err
		}
	}

	return &CommitArena{
		headSig: headSig,
		commits: commits,
		strings: strArena,
		byHash:  byHash,
	}, nil
}

func (ca *CommitArena) Len() int {
	return ca.commits.Len()
}

func (ca *CommitArena) MaterializeRange(start, end int) []*gitv1.GitCommitItem {
	total := ca.commits.Len()
	if start < 0 {
		start = 0
	}
	if end > total {
		end = total
	}
	if start >= end {
		return nil
	}
	slice := ca.commits.Slice()[start:end]
	out := make([]*gitv1.GitCommitItem, len(slice))
	for i := range slice {
		out[i] = ca.materializeOne(&slice[i])
	}
	return out
}

func (ca *CommitArena) FindByHash(hash string) (*gitv1.GitCommitItem, bool) {
	idx, ok := ca.byHash[hashHex64([]byte(hash))]
	if !ok {
		return nil, false
	}
	fc := ca.commits.Get(idx)
	if ca.strings.String(fc.HashRef) != hash {
		return nil, false
	}
	return ca.materializeOne(&fc), true
}

func (ca *CommitArena) materializeOne(fc *FlatCommit) *gitv1.GitCommitItem {
	var parents []string
	if pStr := ca.strings.String(fc.ParentsRef); pStr != "" {
		parents = strings.Fields(pStr)
	}
	var refs []*gitv1.GitRefItem
	if dec := ca.strings.String(fc.DecorateRef); dec != "" {
		refs = parseDecorateRefs(dec)
	}
	return &gitv1.GitCommitItem{
		Hash:      ca.strings.CloneString(fc.HashRef),
		ShortHash: ca.strings.CloneString(fc.ShortRef),
		Parents:   parents,
		Author: &gitv1.GitPersonInfo{
			Name:  ca.strings.CloneString(fc.AuthorRef),
			Email: ca.strings.CloneString(fc.EmailRef),
			Kind:  gitv1.GitAuthorKind(fc.AuthorKind),
		},
		AtUnixMs: fc.AtUnixMs,
		Subject:  ca.strings.CloneString(fc.SubjectRef),
		Body:     ca.strings.CloneString(fc.BodyRef),
		Refs:     refs,
	}
}

// parseDecorateRefs parses `%D` (`HEAD -> main, origin/main, tag: v1.0.0`) into structured `GitRefItem`s.
func parseDecorateRefs(dec string) []*gitv1.GitRefItem {
	parts := strings.Split(dec, ",")
	out := make([]*gitv1.GitRefItem, 0, len(parts))
	for _, raw := range parts {
		tok := strings.TrimSpace(raw)
		if tok == "" || tok == "HEAD" || strings.HasSuffix(tok, "/HEAD") {
			continue
		}
		if after, ok := strings.CutPrefix(tok, "HEAD -> "); ok {
			branch := strings.TrimSpace(after)
			if branch != "" {
				out = append(out, &gitv1.GitRefItem{
					Kind:    gitv1.GitRefKind_GIT_REF_KIND_BRANCH,
					Name:    branch,
					Current: true,
				})
			}
			continue
		}
		if after, ok := strings.CutPrefix(tok, "tag: "); ok {
			tag := strings.TrimSpace(after)
			if tag != "" {
				out = append(out, &gitv1.GitRefItem{
					Kind: gitv1.GitRefKind_GIT_REF_KIND_TAG,
					Name: tag,
				})
			}
			continue
		}
		if strings.ContainsRune(tok, '/') {
			out = append(out, &gitv1.GitRefItem{
				Kind: gitv1.GitRefKind_GIT_REF_KIND_REMOTE,
				Name: tok,
			})
		} else {
			out = append(out, &gitv1.GitRefItem{
				Kind: gitv1.GitRefKind_GIT_REF_KIND_BRANCH,
				Name: tok,
			})
		}
	}
	return out
}
