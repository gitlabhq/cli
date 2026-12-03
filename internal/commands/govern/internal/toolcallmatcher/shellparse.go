package toolcallmatcher

import (
	"strconv"
	"strings"
)

// quotedMetacharacters are the characters that, inside a quoted word, would
// change how a form is split or read if the form held the word unquoted.
const quotedMetacharacters = " \t\n;&|()<>`$'\"\\#"

type word struct {
	text string
	// requote is set when quoting or escaping hid a character in
	// quotedMetacharacters.
	requote bool
	// redirect is set for a word that starts with an unquoted redirection
	// operator, such as `2>&1`, `>` or `<<<`.
	redirect bool
	// target is set for a redirection word that holds its target after the
	// operator, quoted or not, as in `>log` or `>">"`.
	target bool
	// quoted is set when quoting or escaping wrote any part of the word, so
	// that `'if'` is not read as the reserved word.
	quoted bool
}

type parsedCommand struct {
	commands      [][]word
	substitutions []string
	// heredocs holds the body of each here-document.
	heredocs []string
}

type pendingHeredoc struct {
	delimiter string
	stripTabs bool
	// expands is set for an unquoted delimiter, whose body the shell expands,
	// running the command substitutions in it.
	expands bool
}

type parser struct {
	source  string
	parsed  parsedCommand
	words   []word
	current strings.Builder
	inWord  bool
	requote bool
	// quotedWord is set when quoting or escaping wrote any part of current.
	quotedWord bool
	redirect   bool
	target     bool
	// quotedLast is set when quoting or escaping wrote the last character of
	// current, which then cannot start a redirection such as `>&`.
	quotedLast bool
	heredocs   []pendingHeredoc
	// inSubstitution makes the parser stop at the parenthesis that closes a
	// command substitution, after depth subshells inside it have closed.
	inSubstitution bool
	// inTest is set from the `[[` that starts a test command to its `]]`,
	// inside which `(`, `&&` and `||` belong to the test.
	inTest bool
	// caseDepth counts the case commands open, and casePattern is set while
	// a pattern is read, so that its `)` ends the pattern rather than a
	// subshell or command substitution, as in `$(case x in x) ls;; esac)`.
	caseDepth   int
	casePattern bool
	caseWaitsIn bool
	// patternFirst is set until the first word or `(` of a pattern list, and
	// only an `esac` read while it is set ends the case there.
	patternFirst bool
	// piped is set when the command being read follows a `|` or `|&`, where
	// bash runs /usr/bin/time rather than its `time`.
	piped  bool
	depth  int
	closed bool
	cache  *scanCache
}

// scanCache remembers where the command substitutions and arithmetic of one
// source end. When arithmetic turns out not to close, its text is read again
// as a command substitution, and without the cache each level of nesting
// would double the work.
type scanCache struct {
	source     string
	ends       map[int]int
	arithmetic map[int]arithmeticResult
}

type arithmeticResult struct {
	end           int
	closed        bool
	substitutions []string
}

func newScanCache(source string) *scanCache {
	return &scanCache{source: source, ends: map[int]int{}, arithmetic: map[int]arithmeticResult{}}
}

// of returns c when it holds the scans of source, and nil otherwise.
func (c *scanCache) of(source string) *scanCache {
	if c != nil && c.source == source {
		return c
	}
	return nil
}

// parseCommand splits command into the words of each simple command,
// following POSIX quoting: single quotes are literal, and a backslash escapes
// the next character outside quotes, and only `"`, `\`, `$`, a backtick or a
// newline inside double quotes. It also reads ANSI-C quoting, arithmetic and
// here-documents, and collects the bodies of command substitutions, which the
// shell runs as commands of their own.
func parseCommand(command string) parsedCommand {
	p := &parser{source: command, cache: newScanCache(command)}
	p.parseFrom(0)
	return p.parsed
}

// substitutionEnd returns the index of the parenthesis that closes the
// command substitution whose body starts at start, or the length of source.
// It parses the body as commands, so that a quote in a here-document or a
// parenthesis in a string inside it does not end it early.
func (c *scanCache) substitutionEnd(source string, start int) int {
	c = c.of(source)
	if end, ok := c.lookupEnd(start); ok {
		return end
	}
	p := &parser{source: source, inSubstitution: true, cache: c}
	end := p.parseFrom(start)
	if c != nil {
		c.ends[start] = end
	}
	return end
}

func (c *scanCache) lookupEnd(start int) (int, bool) {
	if c == nil {
		return 0, false
	}
	end, ok := c.ends[start]
	return end, ok
}

func (p *parser) parseFrom(start int) int {
	i := start
	for ; i < len(p.source) && !p.closed; i++ {
		i = p.step(i)
		if p.closed {
			break
		}
	}
	p.endCommand()
	return min(i, len(p.source))
}

// step reads the construct that starts at i, and returns the index of its
// last byte.
func (p *parser) step(i int) int {
	source := p.source
	c := source[i]
	rest := source[i:]
	switch {
	case c == '\\':
		if i+1 < len(source) {
			i++
			if source[i] != '\n' {
				p.writeQuoted(source[i : i+1])
			}
		}
	case c == '\'':
		end := closingIndex(source, i+1, '\'')
		p.writeQuoted(source[i+1 : end])
		return end
	case strings.HasPrefix(rest, "$'"):
		end, decoded := readANSIC(source, i+2)
		p.writeQuoted(decoded)
		return end
	case strings.HasPrefix(rest, `$"`):
		return p.readDoubleQuoted(i + 2)
	case c == '"':
		return p.readDoubleQuoted(i + 1)
	case strings.HasPrefix(rest, "$(("):
		if end, ok := p.arithmeticEnd(i + 3); ok {
			return p.writeThrough(i, end, p.writeLiteral)
		}
		return p.readSubstitution(i, i+2, p.cache.substitutionEnd(source, i+2), p.writeLiteral)
	case strings.HasPrefix(rest, "((") && !p.opensGroupInWord():
		end, ok := p.arithmeticEnd(i + 2)
		if !ok {
			p.endCommand()
			p.piped = false
			if p.inSubstitution {
				p.depth++
			}
			return i
		}
		if p.inWord {
			p.endCommand()
		}
		return p.writeThrough(i, end, p.writeLiteral)
	case strings.HasPrefix(rest, "$["):
		return p.writeThrough(i, p.closingBracket(i+2), p.writeLiteral)
	case strings.HasPrefix(rest, "$("):
		return p.readSubstitution(i, i+2, p.cache.substitutionEnd(source, i+2), p.writeLiteral)
	case c == '`':
		return p.readSubstitution(i, i+1, closingIndex(source, i+1, '`'), p.writeLiteral)
	case strings.HasPrefix(rest, "<<<"):
		if !p.startsRedirection() {
			p.endWord()
		}
		p.redirect = true
		p.writeLiteral("<<<")
		return i + 2
	case strings.HasPrefix(rest, "<<"):
		return p.readHeredocOperator(i + 2)
	case c == ' ' || c == '\t':
		p.endWord()
	case c == '#' && !p.inWord:
		end := strings.IndexByte(rest, '\n')
		if end < 0 {
			return len(source)
		}
		return i + end - 1
	case strings.HasPrefix(rest, ";;") || strings.HasPrefix(rest, ";&"):
		// Ending the command first lets a joined `esac`, as in `esac;;`,
		// close its case before the operator is read.
		p.endCommand()
		if p.caseDepth == 0 {
			return i
		}
		p.casePattern, p.patternFirst = true, true
		if strings.HasPrefix(rest, ";;&") {
			return i + 2
		}
		return i + 1
	case p.casePattern && c == '(' && !p.inWord:
		p.patternFirst = false
	case p.casePattern && c == ')' && !p.endsCase(p.current.String(), p.quotedWord):
		p.endWord()
		p.words = nil
		p.casePattern, p.piped = false, false
	case p.casePattern && c == '|':
		p.endWord()
	case p.inTest && (strings.HasPrefix(rest, "&&") || strings.HasPrefix(rest, "||")):
		// Ending a joined `]]`, as in `[[ a ]]&&b`, ends the test first.
		p.endWord()
		if !p.inTest {
			p.endCommand()
			return i + 1
		}
		p.writeLiteral(rest[:2])
		p.endWord()
		return i + 1
	case c == '&' && p.isRedirection(i):
		if strings.HasPrefix(rest, "&>") && !p.startsRedirection() {
			p.endWord()
			p.redirect = true
		}
		p.writeLiteral("&")
	case c == '\n':
		p.endCommand()
		return p.skipHeredocBodies(i)
	case strings.HasPrefix(rest, "||"):
		p.endCommand()
		return i + 1
	case strings.HasPrefix(rest, "|&"):
		p.endCommand()
		p.piped = true
		return i + 1
	case c == '|':
		p.endCommand()
		p.piped = true
	case strings.HasPrefix(rest, "<(") || strings.HasPrefix(rest, ">("):
		p.endWord()
		return p.readSubstitution(i, i+2, p.cache.substitutionEnd(source, i+2), p.writeLiteral)
	case c == '(' && p.opensGroupInWord():
		end, substitutions := groupEnd(p.cache, source, i+1)
		p.parsed.substitutions = append(p.parsed.substitutions, substitutions...)
		return p.writeThrough(i, end, p.writeLiteral)
	case c == '(':
		p.endCommand()
		p.piped = false
		if p.inSubstitution {
			p.depth++
		}
	case c == ')':
		p.endCommand()
		if p.inSubstitution {
			if p.depth == 0 {
				p.closed = true
				return i
			}
			p.depth--
		}
	case c == ';' || c == '&':
		p.endCommand()
	case c == '<' || c == '>':
		if !p.startsRedirection() && !p.inRedirectionOperator() {
			p.endWord()
		}
		p.redirect = true
		if strings.HasPrefix(rest, ">|") {
			p.writeLiteral(">|")
			return i + 1
		}
		p.writeLiteral(source[i : i+1])
	default:
		p.writeLiteral(source[i : i+1])
	}
	return i
}

// writeThrough keeps source from open to end, inclusive, in the current
// word, and returns end.
func (p *parser) writeThrough(open, end int, write func(string)) int {
	write(p.source[open:min(end+1, len(p.source))])
	return end
}

// readSubstitution records the body of a command substitution from start up
// to end, keeps the whole substitution from open in the current word, and
// returns end.
func (p *parser) readSubstitution(open, start, end int, write func(string)) int {
	p.parsed.substitutions = append(p.parsed.substitutions, p.source[start:end])
	return p.writeThrough(open, end, write)
}

func (p *parser) writeLiteral(text string) {
	p.target = p.target || (p.redirect && strings.Trim(text, "<>&|") != "")
	p.current.WriteString(text)
	p.inWord = true
	p.quotedLast = false
}

func (p *parser) writeQuoted(text string) {
	p.target = p.target || p.redirect
	p.current.WriteString(text)
	p.inWord = true
	p.quotedLast = true
	p.quotedWord = true
	p.requote = p.requote || strings.ContainsAny(text, quotedMetacharacters)
}

func (p *parser) endWord() {
	if p.inWord {
		text := p.current.String()
		endsCase := p.endsCase(text, p.quotedWord)
		p.patternFirst = false
		switch {
		case p.quotedWord:
		case text == "[[" && !p.casePattern && p.onlyReservedWords():
			p.inTest = true
		case text == "]]":
			p.inTest = false
		case text == "case" && !p.casePattern && p.onlyReservedWords():
			p.caseDepth++
			p.caseWaitsIn = true
		case text == "in" && p.caseWaitsIn:
			p.caseWaitsIn = false
			p.casePattern, p.patternFirst = true, true
		case endsCase:
			p.caseDepth--
			p.casePattern, p.caseWaitsIn = false, false
		}
		p.words = append(p.words, word{text: text, requote: p.requote, redirect: p.redirect, target: p.target, quoted: p.quotedWord})
	}
	p.current.Reset()
	p.inWord = false
	p.requote = false
	p.quotedWord = false
	p.redirect = false
	p.target = false
}

// startsRedirection reports whether a `<` or `>` written next starts a
// redirection: the word so far is unquoted and empty, a file descriptor
// number, a `{name}` descriptor, or the `&` of `&>`.
func (p *parser) startsRedirection() bool {
	if p.quotedWord {
		return false
	}
	prefix := p.current.String()
	if prefix == "&" || (strings.HasPrefix(prefix, "{") && strings.HasSuffix(prefix, "}")) {
		return true
	}
	return strings.Trim(prefix, "0123456789") == ""
}

// opensGroupInWord reports whether a `(` written next opens a group that
// belongs to the current word rather than a subshell: an array value, as in
// `files=(a b)`, or a group in a `[[` test, as in `[[ $x =~ (a b) ]]`.
func (p *parser) opensGroupInWord() bool {
	if p.inTest {
		return true
	}
	text := p.current.String()
	return !p.quotedWord && strings.HasSuffix(text, "=") && isAssignment(text)
}

// groupEnd returns the index of the parenthesis that closes the group whose
// text starts at start, and the command substitutions in the group.
func groupEnd(c *scanCache, source string, start int) (int, []string) {
	p := &parser{source: source, inSubstitution: true, cache: c.of(source)}
	return p.parseFrom(start), p.parsed.substitutions
}

// inRedirectionOperator reports whether current holds only a redirection
// operator so far, which a `<` or `>` continues, as in `>>` or `<>`.
func (p *parser) inRedirectionOperator() bool {
	return p.redirect && !p.target
}

// endsCase reports whether the word text ends the innermost case command:
// an unquoted `esac` that starts a command in its body, or that starts a
// pattern list without a `(`. Elsewhere in a pattern list it is a pattern.
func (p *parser) endsCase(text string, quoted bool) bool {
	if quoted || text != "esac" || p.caseDepth == 0 {
		return false
	}
	if p.casePattern {
		return p.patternFirst
	}
	return p.onlyReservedWords()
}

// onlyReservedWords reports whether the words read so far are only reserved
// words, such as the `if` before `[[`, so that the next word starts the
// command. That includes a `time`, or `time -p`, where a list starts, which
// is where every bash reads it as its reserved word. After `!`, `if` or
// `while` only newer bash does, and reading it as /usr/bin/time there
// keeps a case that bash 3.2 never opens from hiding the commands after it.
func (p *parser) onlyReservedWords() bool {
	words := p.words
	start := 0
	for start < len(words) && isListStarter(words[start]) {
		start++
	}
	if start < len(words) && isUnquoted(words[start], "time") && (start > 0 || !p.piped) {
		start++
		if start < len(words) && isUnquoted(words[start], "-p") {
			start++
		}
	}
	for _, w := range words[start:] {
		if _, ok := reservedWords[w.text]; !ok || w.quoted {
			return false
		}
	}
	return true
}

var listStarters = set("{", "then", "else", "do")

func isListStarter(w word) bool {
	_, ok := listStarters[w.text]
	return ok && !w.quoted
}

func isUnquoted(w word, text string) bool {
	return !w.quoted && w.text == text
}

func (p *parser) endCommand() {
	p.endWord()
	p.inTest = false
	if len(p.words) > 0 {
		p.parsed.commands = append(p.parsed.commands, p.words)
		p.words = nil
		p.piped = false
	}
}

// readDoubleQuoted reads the double-quoted text from start, and returns the
// index of the closing quote.
func (p *parser) readDoubleQuoted(start int) int {
	source := p.source
	p.writeQuoted("")
	for i := start; i < len(source); i++ {
		c := source[i]
		rest := source[i:]
		switch {
		case c == '"':
			return i
		case c == '\\' && i+1 < len(source) && strings.IndexByte("\"\\$`\n", source[i+1]) >= 0:
			i++
			if source[i] != '\n' {
				p.writeQuoted(source[i : i+1])
			}
		case strings.HasPrefix(rest, "$(("):
			if end, ok := p.arithmeticEnd(i + 3); ok {
				i = p.writeThrough(i, end, p.writeQuoted)
			} else {
				i = p.readSubstitution(i, i+2, p.cache.substitutionEnd(source, i+2), p.writeQuoted)
			}
		case strings.HasPrefix(rest, "$("):
			i = p.readSubstitution(i, i+2, p.cache.substitutionEnd(source, i+2), p.writeQuoted)
		case c == '`':
			i = p.readSubstitution(i, i+1, closingIndex(source, i+1, '`'), p.writeQuoted)
		default:
			p.writeQuoted(source[i : i+1])
		}
	}
	return len(source)
}

// readANSIC reads `$'...'` text from start, decoding the escapes that can
// spell a command, and returns the index of the closing quote and the text.
func readANSIC(source string, start int) (int, string) {
	var text strings.Builder
	for i := start; i < len(source); i++ {
		c := source[i]
		switch {
		case c == '\'':
			return i, text.String()
		case c == '\\' && i+1 < len(source):
			i++
			i = decodeEscape(source, i, &text)
		default:
			text.WriteByte(c)
		}
	}
	return len(source), text.String()
}

var simpleEscapes = map[byte]byte{
	'a': '\a', 'b': '\b', 'e': 0x1b, 'E': 0x1b, 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v',
	'\\': '\\', '\'': '\'', '"': '"', '?': '?',
}

// decodeEscape writes the escape whose letter is at i, and returns the index
// of its last byte.
func decodeEscape(source string, i int, text *strings.Builder) int {
	if decoded, ok := simpleEscapes[source[i]]; ok {
		text.WriteByte(decoded)
		return i
	}
	const hex = "0123456789abcdefABCDEF"
	digits, base, maxDigits, bitSize := "01234567", 8, 3, 8
	start := i
	switch source[i] {
	case 'x':
		digits, base, maxDigits, start = hex, 16, 2, i+1
	case 'u':
		digits, base, maxDigits, bitSize, start = hex, 16, 4, 32, i+1
	case 'U':
		digits, base, maxDigits, bitSize, start = hex, 16, 8, 32, i+1
	}
	end := start
	for end < len(source) && end-start < maxDigits && strings.IndexByte(digits, source[end]) >= 0 {
		end++
	}
	value, err := strconv.ParseUint(source[start:end], base, bitSize)
	if err != nil {
		text.WriteByte('\\')
		text.WriteByte(source[i])
		return i
	}
	if bitSize == 8 {
		text.WriteByte(byte(value))
	} else {
		text.WriteRune(rune(value))
	}
	return end - 1
}

// readHeredocOperator records the delimiter of a here-document whose `<<`
// ends before start, and returns the index of the delimiter's last byte.
func (p *parser) readHeredocOperator(start int) int {
	source := p.source
	i := start
	if current := p.current.String(); !p.quotedWord && current != "" && strings.Trim(current, "0123456789") == "" {
		// The digits name the file descriptor the here-document is read
		// into, as in `0<<EOF`, and are not a word of the command.
		p.current.Reset()
		p.inWord = false
	}
	doc := pendingHeredoc{expands: true}
	if i < len(source) && source[i] == '-' {
		doc.stripTabs = true
		i++
	}
	for i < len(source) && (source[i] == ' ' || source[i] == '\t') {
		i++
	}
	var delimiter strings.Builder
	for ; i < len(source) && strings.IndexByte(" \t\n;&|()<>", source[i]) < 0; i++ {
		switch {
		case strings.HasPrefix(source[i:], "$'"), strings.HasPrefix(source[i:], `$"`):
			doc.expands = false
		case strings.IndexByte(`'"\`, source[i]) >= 0:
			doc.expands = false
		default:
			delimiter.WriteByte(source[i])
		}
	}
	p.endWord()
	if delimiter.Len() > 0 {
		doc.delimiter = delimiter.String()
		p.heredocs = append(p.heredocs, doc)
	}
	return i - 1
}

// skipHeredocBodies reads the bodies of the here-documents whose operators
// came before the newline at i, and returns the index of the newline that
// ends the last body.
func (p *parser) skipHeredocBodies(i int) int {
	source := p.source
	for _, doc := range p.heredocs {
		var body []string
		for i < len(source) {
			line, _, found := strings.Cut(source[i+1:], "\n")
			if found {
				i += len(line) + 1
			} else {
				i = len(source)
			}
			if doc.stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == doc.delimiter {
				break
			}
			body = append(body, line)
		}
		text := strings.Join(body, "\n")
		p.parsed.heredocs = append(p.parsed.heredocs, text)
		if doc.expands {
			p.parsed.substitutions = append(p.parsed.substitutions, expandedSubstitutions(text)...)
		}
	}
	p.heredocs = nil
	return i
}

// expandedSubstitutions returns the bodies of the command substitutions that
// the shell runs when it expands text, as it does for a here-document.
func expandedSubstitutions(text string) []string {
	var substitutions []string
	cache := newScanCache(text)
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' {
			i++
		} else if end, body, ok := cache.substitutionAt(text, i); ok {
			substitutions = append(substitutions, body)
			i = end
		}
	}
	return substitutions
}

// substitutionAt returns the index of the last byte and the body of the
// command substitution that starts at i, if one does. `$((` starts
// arithmetic, which may hold command substitutions of its own.
func (c *scanCache) substitutionAt(source string, i int) (int, string, bool) {
	rest := source[i:]
	switch {
	case strings.HasPrefix(rest, "$(("):
	case strings.HasPrefix(rest, "$("):
		end := c.substitutionEnd(source, i+2)
		return end, source[i+2 : end], true
	case rest[0] == '`':
		end := closingIndex(source, i+1, '`')
		return end, source[i+1 : end], true
	}
	return 0, "", false
}

// isRedirection reports whether the `&` at i belongs to a redirection such as
// `2>&1`, `>&2` or `&>file` rather than ending a command.
func (p *parser) isRedirection(i int) bool {
	if i+1 < len(p.source) && p.source[i+1] == '>' {
		return true
	}
	if p.quotedLast {
		return false
	}
	text := p.current.String()
	return strings.HasSuffix(text, ">") || strings.HasSuffix(text, "<")
}

// closingIndex returns the index of the next quote at or after start that a
// backslash does not escape, or the length of source.
func closingIndex(source string, start int, quote byte) int {
	for i := start; i < len(source); i++ {
		switch source[i] {
		case '\\':
			if quote != '\'' {
				i++
			}
		case quote:
			return i
		}
	}
	return len(source)
}

// arithmeticEnd returns the index of the last parenthesis of the `))` that
// closes arithmetic starting at start, and records the command substitutions
// in it. Outside them, a `<<` in arithmetic is a shift, not a here-document.
// It reports false when a `)` it did not open is not followed by another,
// or nothing closes it, which bash then reads as nested subshells or a
// command substitution of one, as in `((npm publish) )`.
func (p *parser) arithmeticEnd(start int) (int, bool) {
	c := p.cache.of(p.source)
	if c != nil {
		if r, ok := c.arithmetic[start]; ok {
			if r.closed {
				p.parsed.substitutions = append(p.parsed.substitutions, r.substitutions...)
			}
			return r.end, r.closed
		}
	}
	end, closed, substitutions := p.scanArithmetic(start)
	if c != nil {
		c.arithmetic[start] = arithmeticResult{end: end, closed: closed, substitutions: substitutions}
	}
	if closed {
		p.parsed.substitutions = append(p.parsed.substitutions, substitutions...)
	}
	return end, closed
}

func (p *parser) scanArithmetic(start int) (int, bool, []string) {
	source := p.source
	depth := 0
	var substitutions []string
	for i := start; i < len(source); i++ {
		if end, body, ok := p.cache.substitutionAt(source, i); ok {
			substitutions = append(substitutions, body)
			i = end
			continue
		}
		switch source[i] {
		case '\\':
			i++
		case '\'':
			i = closingIndex(source, i+1, '\'')
		case '"':
			end := closingIndex(source, i+1, '"')
			for j := i + 1; j < end; j++ {
				if subEnd, body, ok := p.cache.substitutionAt(source, j); ok {
					substitutions = append(substitutions, body)
					j = subEnd
				}
			}
			i = end
		case '(':
			depth++
		case ')':
			switch {
			case depth > 0:
				depth--
			case i+1 < len(source) && source[i+1] == ')':
				return i + 1, true, substitutions
			default:
				return len(source), false, nil
			}
		}
	}
	return len(source), false, nil
}

// closingBracket returns the index of the bracket that closes `$[` arithmetic
// starting at start, or the length of source, and records the command
// substitutions in it.
func (p *parser) closingBracket(start int) int {
	source := p.source
	depth := 0
	for i := start; i < len(source); i++ {
		if end, body, ok := p.cache.substitutionAt(source, i); ok {
			p.parsed.substitutions = append(p.parsed.substitutions, body)
			i = end
			continue
		}
		switch source[i] {
		case '[':
			depth++
		case ']':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return len(source)
}
