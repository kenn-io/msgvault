package config

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/creachadair/tomledit/parser"
	"github.com/creachadair/tomledit/scanner"
)

type inlineFolderEntry struct {
	key                           string
	start, valueStart, end, comma int
}

// editInlineFolders changes one value without rewriting the rest of the table.
func editInlineFolders(lines []tomlLine, identifier string, folders []string) ([]byte, error) {
	var table []string
	structural := tomlStructuralLines(lines)
	for i, line := range lines {
		if !structural[i] {
			continue
		}
		if parsed, _, ok := parseTOMLTable(line.body); ok {
			table = parsed
			continue
		}
		key, ok := assignmentKey(line.body)
		if !ok || !equalPath(appendPath(table, key), []string{"sync", "imap_skip_folders"}) {
			continue
		}
		end, _, _, err := assignmentSpan(lines, i)
		if err != nil {
			return nil, err
		}
		start := len(joinTOMLLines(lines[:i]))
		finish := len(joinTOMLLines(lines[:end+1]))
		content := joinTOMLLines(lines)
		equal := indexOutsideTOMLEquals(line.body)
		valueStart := start + equal + 1
		updated, err := editInlineFolderValue(string(content[valueStart:finish]), identifier, folders)
		if err != nil {
			return nil, err
		}
		return append(append(content[:valueStart:valueStart], updated...), content[finish:]...), nil
	}
	return nil, fmt.Errorf("%w: inline sync settings cannot be edited", ErrAmbiguousConfigTarget)
}

func editInlineFolderValue(value, identifier string, folders []string) ([]byte, error) {
	type token struct {
		kind       scanner.Token
		start, end int
	}
	var tokens []token
	var comments []token
	s := scanner.New(strings.NewReader(value))
	for {
		err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("scan inline folders: %w", err)
		}
		span := s.Span()
		if s.Token() == scanner.Comment {
			comments = append(comments, token{s.Token(), span.Pos, span.End})
		} else if s.Token() != scanner.Newline {
			tokens = append(tokens, token{s.Token(), span.Pos, span.End})
		}
	}
	if len(tokens) < 2 || tokens[0].kind != scanner.LInline {
		return nil, errors.New("invalid inline folders")
	}
	var entries []inlineFolderEntry
	closePos := -1
	for i := 1; i < len(tokens); {
		if tokens[i].kind == scanner.RInline {
			closePos = tokens[i].start
			break
		}
		start := tokens[i].start
		for i < len(tokens) && tokens[i].kind != scanner.Equal {
			i++
		}
		if i+1 >= len(tokens) || tokens[i+1].kind != scanner.LBracket {
			return nil, errors.New("invalid inline folder entry")
		}
		key, err := parser.ParseKey(strings.TrimSpace(value[start:tokens[i].start]))
		if err != nil || len(key) != 1 {
			return nil, errors.New("invalid inline folder key")
		}
		i++
		valueStart, depth := tokens[i].start, 0
		for ; i < len(tokens); i++ {
			if tokens[i].kind == scanner.LBracket {
				depth++
			}
			if tokens[i].kind == scanner.RBracket {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if i >= len(tokens) {
			return nil, errors.New("invalid inline folder value")
		}
		entry := inlineFolderEntry{key: key[0], start: start, valueStart: valueStart, end: tokens[i].end, comma: -1}
		i++
		if i < len(tokens) && tokens[i].kind == scanner.Comma {
			entry.comma = tokens[i].start
			i++
		}
		entries = append(entries, entry)
	}
	if closePos < 0 {
		return nil, errors.New("invalid inline folders")
	}
	if folders == nil {
		folders = []string{}
	}
	encoded, err := encodeTOMLValue(folders)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		if entry.key != identifier {
			continue
		}
		var retained strings.Builder
		for _, comment := range comments {
			if comment.start >= entry.valueStart && comment.end <= entry.end {
				retained.WriteByte('\n')
				retained.WriteString(value[comment.start:comment.end])
			}
		}
		if retained.Len() > 0 {
			retained.WriteByte('\n')
		}
		if len(folders) != 0 {
			if retained.Len() > 0 {
				encoded = strings.TrimSuffix(encoded, "]") + retained.String() + "]"
			}
			return []byte(value[:entry.valueStart] + encoded + value[entry.end:]), nil
		}
		comma := entry.comma
		if comma < 0 && i > 0 {
			comma = entries[i-1].comma
		}
		if comma >= 0 && comma < entry.start {
			value = value[:comma] + value[comma+1:entry.start] + retained.String() + value[entry.end:]
		} else if comma >= 0 {
			value = value[:entry.start] + retained.String() + value[entry.end:comma] + value[comma+1:]
		} else {
			value = value[:entry.start] + retained.String() + value[entry.end:]
		}
		return []byte(value), nil
	}
	if len(folders) == 0 {
		return []byte(value), nil
	}
	if len(entries) > 0 {
		last := entries[len(entries)-1]
		if last.comma < 0 {
			value = value[:last.end] + "," + value[last.end:]
			closePos++
		}
	}
	return []byte(value[:closePos] + " " + encodeTOMLPathSuffix([]string{identifier}) + " = " + encoded + " " + value[closePos:]), nil
}
