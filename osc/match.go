// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package osc

import "fmt"

const (
	maxPatternSegments = 64
	maxSegmentBytes    = 256
)

// ValidatePattern validates an OSC 1.0/1.1 address pattern, rejecting missing
// leading '/', overlong patterns, illegal OSC control/delimiter characters,
// trailing '/', unclosed or empty '[...]' character classes, stray ']' or '}',
// and unclosed or nested '{...}' brace alternations.
func ValidatePattern(pattern string) error {
	if len(pattern) == 0 || pattern[0] != '/' {
		return fmt.Errorf("%w: must start with '/'", ErrInvalidPattern)
	}
	if len(pattern) > DefaultMaxAddressBytes*2 {
		return fmt.Errorf("%w: exceeds maximum length", ErrInvalidPattern)
	}
	var patParts [maxPatternSegments]string
	pCount, ok := splitOSCPatternParts(pattern, &patParts)
	if !ok || pCount == 0 {
		return ErrInvalidPattern
	}
	if pattern != "/" && patParts[pCount-1] == "" {
		return fmt.Errorf("%w: trailing '/' cannot match any OSC address", ErrInvalidPattern)
	}
	for pi := 0; pi < pCount; pi++ {
		seg := patParts[pi]
		if seg == "" {
			continue // '//' cross-part wildcard (or root "/")
		}
		if err := validatePatternSegment(seg, true); err != nil {
			return err
		}
	}
	return nil
}

func validatePatternSegment(pat string, allowBraces bool) error {
	if len(pat) > maxSegmentBytes {
		return ErrInvalidPattern
	}
	for i := 0; i < len(pat); {
		ch := pat[i]
		if ch <= 0x1F || ch == 0x7F || ch == ' ' || ch == '#' {
			return fmt.Errorf("%w: illegal character %q", ErrInvalidPattern, ch)
		}
		switch ch {
		case ',':
			return fmt.Errorf("%w: unexpected ',' outside brace alternation", ErrInvalidPattern)
		case '[':
			closeIdx := findCharClassEnd(pat, i+1)
			if closeIdx < 0 {
				return fmt.Errorf("%w: unclosed '[' character class", ErrInvalidPattern)
			}
			cls := pat[i+1 : closeIdx]
			if cls == "" || cls == "!" {
				return fmt.Errorf("%w: empty '[' character class", ErrInvalidPattern)
			}
			for k := 0; k < len(cls); k++ {
				if cls[k] <= 0x1F || cls[k] == 0x7F || cls[k] == ' ' || cls[k] == '#' {
					return fmt.Errorf("%w: illegal character in '[...]' class", ErrInvalidPattern)
				}
			}
			i = closeIdx + 1
		case ']':
			return fmt.Errorf("%w: unmatched ']'", ErrInvalidPattern)
		case '{':
			if !allowBraces {
				return fmt.Errorf("%w: nested '{' brace alternation", ErrInvalidPattern)
			}
			closeIdx := findBraceEnd(pat, i+1)
			if closeIdx < 0 {
				return fmt.Errorf("%w: unclosed or nested '{' brace alternation", ErrInvalidPattern)
			}
			body := pat[i+1 : closeIdx]
			if body == "" {
				return fmt.Errorf("%w: empty '{}' brace alternation", ErrInvalidPattern)
			}
			altStart := 0
			for k := 0; k <= len(body); k++ {
				if k == len(body) || body[k] == ',' {
					alt := body[altStart:k]
					if err := validatePatternSegment(alt, false); err != nil {
						return err
					}
					altStart = k + 1
				}
			}
			i = closeIdx + 1
		case '}':
			return fmt.Errorf("%w: unmatched '}'", ErrInvalidPattern)
		default:
			i++
		}
	}
	return nil
}

// MatchPattern matches an OSC 1.0/1.1 address pattern (supporting *, ?, [...],
// [!a-z], {foo,bar}, and // cross-part wildcards) against a concrete OSC address
// in guaranteed O(|pattern| * |address|) time with zero panics and zero heap
// allocations on legal-length OSC addresses.
//
// Malformed patterns (missing leading '/', unclosed '[' or '{', nested '{')
// return false cleanly and never panic.
func MatchPattern(pattern, address string) bool {
	if len(pattern) == 0 || len(address) == 0 || pattern[0] != '/' || address[0] != '/' {
		return false
	}
	if len(pattern) > DefaultMaxAddressBytes*2 || len(address) > DefaultMaxAddressBytes*2 {
		return false
	}

	// Fast path when pattern contains no OSC metacharacters.
	if !hasPatternMeta(pattern) {
		return pattern == address
	}

	var patParts [maxPatternSegments]string
	var addrParts [maxPatternSegments]string
	pCount, ok := splitOSCPatternParts(pattern, &patParts)
	if !ok {
		return false
	}
	aCount, ok := splitOSCAddressParts(address, &addrParts)
	if !ok {
		return false
	}

	// Iterative segment-level DP supporting OSC 1.1 '//' (represented as empty
	// pattern segment "" at non-final position matching 0 or more address parts).
	var dp [maxPatternSegments + 1]bool
	var nextDP [maxPatternSegments + 1]bool
	dp[0] = true

	for pi := 0; pi < pCount; pi++ {
		pSeg := patParts[pi]
		clear(nextDP[:aCount+1])
		if pSeg == "" && pi < pCount-1 {
			// '//' descendant wildcard: matches zero or more address segments,
			// followed by patParts[pi+1] matching the target segment.
			seen := false
			for ai := 0; ai <= aCount; ai++ {
				if dp[ai] {
					seen = true
				}
				if seen {
					nextDP[ai] = true
				}
			}
		} else {
			for ai := 0; ai < aCount; ai++ {
				if dp[ai] && matchSegment(pSeg, addrParts[ai]) {
					nextDP[ai+1] = true
				}
			}
		}
		dp = nextDP
	}
	return dp[aCount]
}

func hasPatternMeta(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '[', ']', '{', '}':
			return true
		case '/':
			if i+1 < len(s) && s[i+1] == '/' {
				return true
			}
		}
	}
	return false
}

func splitOSCPatternParts(s string, dst *[maxPatternSegments]string) (int, bool) {
	if s == "/" {
		dst[0] = ""
		return 1, true
	}
	n := 0
	i := 1 // skip leading '/'
	for {
		if n >= maxPatternSegments {
			return 0, false
		}
		start := i
		for i < len(s) && s[i] != '/' {
			i++
		}
		seg := s[start:i]
		if len(seg) > maxSegmentBytes {
			return 0, false
		}
		dst[n] = seg
		n++
		if i >= len(s) {
			break
		}
		i++ // consume '/'
	}
	return n, true
}

func splitOSCAddressParts(s string, dst *[maxPatternSegments]string) (int, bool) {
	if s == "/" {
		dst[0] = ""
		return 1, true
	}
	n := 0
	i := 1
	for {
		if n >= maxPatternSegments {
			return 0, false
		}
		start := i
		for i < len(s) && s[i] != '/' {
			if s[i] <= 0x1F || s[i] == ' ' || s[i] == '#' || s[i] == ',' {
				return 0, false
			}
			i++
		}
		seg := s[start:i]
		if len(seg) == 0 || len(seg) > maxSegmentBytes {
			return 0, false
		}
		dst[n] = seg
		n++
		if i >= len(s) {
			break
		}
		i++
	}
	return n, true
}

func matchSegment(pat, seg string) bool {
	if len(seg) > maxSegmentBytes {
		return false
	}
	var curr [maxSegmentBytes + 1]bool
	curr[0] = true
	if !advanceTokens(pat, seg, &curr, true) {
		return false
	}
	return curr[len(seg)]
}

func advanceTokens(pat, seg string, curr *[maxSegmentBytes + 1]bool, allowBraces bool) bool {
	segLen := len(seg)
	var next [maxSegmentBytes + 1]bool
	var unionOut [maxSegmentBytes + 1]bool
	var branch [maxSegmentBytes + 1]bool

	for i := 0; i < len(pat); {
		ch := pat[i]
		switch ch {
		case '*':
			for i < len(pat) && pat[i] == '*' {
				i++
			}
			seen := false
			for j := 0; j <= segLen; j++ {
				if curr[j] {
					seen = true
				}
				if seen {
					curr[j] = true
				}
			}

		case '?':
			i++
			clear(next[:segLen+1])
			for j := 0; j < segLen; j++ {
				if curr[j] {
					next[j+1] = true
				}
			}
			copy(curr[:segLen+1], next[:segLen+1])

		case '[':
			closeIdx := findCharClassEnd(pat, i+1)
			if closeIdx < 0 {
				return false
			}
			cls := pat[i+1 : closeIdx]
			i = closeIdx + 1
			clear(next[:segLen+1])
			for j := 0; j < segLen; j++ {
				if curr[j] && matchCharClass(cls, seg[j]) {
					next[j+1] = true
				}
			}
			copy(curr[:segLen+1], next[:segLen+1])

		case ']':
			return false

		case '{':
			if !allowBraces {
				return false
			}
			closeIdx := findBraceEnd(pat, i+1)
			if closeIdx < 0 {
				return false
			}
			body := pat[i+1 : closeIdx]
			i = closeIdx + 1

			clear(unionOut[:segLen+1])
			altStart := 0
			for k := 0; k <= len(body); k++ {
				if k == len(body) || body[k] == ',' {
					alt := body[altStart:k]
					copy(branch[:segLen+1], curr[:segLen+1])
					if !advanceTokens(alt, seg, &branch, false) {
						return false
					}
					for j := 0; j <= segLen; j++ {
						if branch[j] {
							unionOut[j] = true
						}
					}
					altStart = k + 1
				}
			}
			copy(curr[:segLen+1], unionOut[:segLen+1])

		case '}':
			return false

		default:
			i++
			clear(next[:segLen+1])
			for j := 0; j < segLen; j++ {
				if curr[j] && seg[j] == ch {
					next[j+1] = true
				}
			}
			copy(curr[:segLen+1], next[:segLen+1])
		}
	}
	return true
}

func findCharClassEnd(pat string, start int) int {
	i := start
	if i < len(pat) && pat[i] == '!' {
		i++
	}
	if i < len(pat) && pat[i] == ']' {
		i++ // literal ']' as first char in class
	}
	for ; i < len(pat); i++ {
		if pat[i] == ']' {
			return i
		}
	}
	return -1
}

func findBraceEnd(pat string, start int) int {
	inClass := false
	for i := start; i < len(pat); i++ {
		if inClass {
			if pat[i] == ']' {
				inClass = false
			}
			continue
		}
		switch pat[i] {
		case '[':
			end := findCharClassEnd(pat, i+1)
			if end < 0 {
				return -1
			}
			i = end
		case '{':
			return -1 // nested braces are invalid in OSC 1.0
		case '}':
			return i
		}
	}
	return -1
}

func matchCharClass(cls string, c byte) bool {
	negate := false
	i := 0
	if i < len(cls) && cls[i] == '!' {
		negate = true
		i++
	}
	matched := false
	for i < len(cls) {
		if i+2 < len(cls) && cls[i+1] == '-' {
			lo, hi := cls[i], cls[i+2]
			if lo > hi {
				lo, hi = hi, lo
			}
			if c >= lo && c <= hi {
				matched = true
			}
			i += 3
			continue
		}
		if cls[i] == c {
			matched = true
		}
		i++
	}
	if negate {
		return !matched
	}
	return matched
}
