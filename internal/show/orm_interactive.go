package show

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/krizi/kubectl-orm/internal/ormquery"
	"golang.org/x/term"
)

func ormTerminal(stream any) bool {
	file, ok := stream.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

func (s *ormSession) watch(ctx context.Context, expr string) error {
	if s.options.WatchInterval <= 0 {
		return errors.New("--interval must be greater than zero")
	}
	q, err := ormquery.Parse(expr)
	if err != nil {
		return err
	}
	repaint := ormTerminal(s.out) && os.Getenv("TERM") != "dumb"
	var previous, lastError string
	first := true
	for ctx.Err() == nil {
		var frame strings.Builder
		err := s.query(ctx, q, &frame)
		if ctx.Err() != nil {
			return nil
		}
		var partial *ormquery.IncompleteSecretReferences
		if err != nil && !errors.As(err, &partial) {
			if first {
				return err
			}
			if lastError != err.Error() {
				if _, writeErr := fmt.Fprintf(s.diagnostic, "watch: %v (retrying)\n", err); writeErr != nil {
					return writeErr
				}
				lastError = err.Error()
			}
		} else {
			if partial != nil && partial.Error() != lastError {
				if _, err := fmt.Fprintln(s.diagnostic, partial); err != nil {
					return err
				}
				lastError = partial.Error()
			} else if partial == nil {
				lastError = ""
			}
			if next := frame.String(); first || next != previous {
				separator := ""
				if !first {
					separator = "\n"
					if repaint {
						separator = "\x1b[H\x1b[2J"
					}
				}
				if _, err := io.WriteString(s.out, separator+next); err != nil {
					return err
				}
				previous, first = next, false
			}
		}
		timer := time.NewTimer(s.options.WatchInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	return nil
}

const shellHelp = `FROM ... or SELECT ...   Execute a query
entities                 List entity types
describe ENTITY          Show properties and named associations
explain QUERY            Show the ORM and SQLite plans
view [NAME]              List or execute saved queries (alias: views)
view describe NAME       Show the query and its published columns
help                     Show these commands
exit                     Leave the shell (or use EOF)
Tab after FROM lists entities. Tab after JOIN alias. lists named relations.
End a line with \ to continue it on the next line.
`

func (s *ormSession) shellCommand(ctx context.Context, line string) (quit bool, err error) {
	line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ";"))
	if line == "" {
		return false, nil
	}
	word, rest := line, ""
	if i := strings.IndexFunc(line, unicode.IsSpace); i >= 0 {
		word, rest = line[:i], strings.TrimSpace(line[i:])
	}
	switch strings.ToLower(word) {
	case "exit", "quit", ".exit", ".quit", `\q`:
		if rest != "" {
			return false, errors.New("exit takes no arguments")
		}
		return true, nil
	case "help", ".help", `\?`:
		_, err := io.WriteString(s.out, shellHelp)
		return false, err
	case "select", "from":
		return false, s.execute(ctx, "query", line)
	case "entities":
		if rest != "" {
			return false, errors.New("entities takes no arguments")
		}
		return false, s.execute(ctx, "entities", "")
	case "view", "views":
		fields := strings.Fields(rest)
		if len(fields) == 2 {
			switch {
			case strings.EqualFold(fields[0], "describe"):
				return false, s.execute(ctx, "view-describe", fields[1])
			case fields[1] == "--show-columns":
				return false, s.execute(ctx, "view-columns", fields[0])
			case fields[0] == "--show-columns":
				return false, s.execute(ctx, "view-columns", fields[1])
			}
		}
		if rest == "--show-columns" {
			return false, s.execute(ctx, "view-columns", "")
		}
		if len(rest) >= 2 && (rest[0] == '"' || rest[0] == '\'') && rest[len(rest)-1] == rest[0] {
			rest = rest[1 : len(rest)-1]
		}
		return false, s.execute(ctx, "view", rest)
	case "describe", "query", "explain":
		if rest == "" {
			return false, fmt.Errorf("%s requires an argument", word)
		}
		if len(rest) >= 2 && (rest[0] == '"' || rest[0] == '\'') && rest[len(rest)-1] == rest[0] {
			rest = rest[1 : len(rest)-1]
		}
		return false, s.execute(ctx, strings.ToLower(word), rest)
	default:
		return false, fmt.Errorf("unknown shell command %q (use help)", word)
	}
}

// Use raw input only while editing a line. Query output and interrupts during
// execution retain the caller's terminal settings.
func (s *ormSession) prepareShellPrompt(editor *term.Terminal, prompt, prefix string) (func() error, error) {
	width, height, err := term.GetSize(int(s.diagnostic.(*os.File).Fd()))
	if err != nil || width <= 0 || height <= 0 {
		width, height = 80, 24
	}
	editor.SetPrompt(prompt)
	if err := editor.SetSize(width, height); err != nil {
		return nil, err
	}
	s.setShellCompletion(editor, prefix, width)
	fd := int(s.in.(*os.File).Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	return func() error { return term.Restore(fd, state) }, nil
}

// A prompt shares its schema across Tab presses. The next command can see
// updated manifests or API types discovered by the preceding query.
func (s *ormSession) setShellCompletion(editor *term.Terminal, prefix string, width int) {
	var schema *ormSnapshot
	editor.AutoCompleteCallback = func(line string, pos int, key rune) (string, int, bool) {
		if key != '\t' {
			return "", 0, false
		}
		if schema == nil {
			var err error
			schema, err = s.options.ormSchema(s.catalog.forInput(), s.in, s.policy)
			if err != nil {
				fmt.Fprintf(editor, "completion: %v\n", err)
				return line, pos, true
			}
		}
		completed, cursor, matches := schema.queries().Complete(prefix+line, len(prefix)+pos)
		if len(matches) > 1 {
			io.WriteString(editor, shellMatchList(matches, width))
		}
		return completed[len(prefix):], cursor - len(prefix), true
	}
}

func shellMatchList(matches []string, width int) string {
	var list strings.Builder
	used := 0
	for _, name := range matches {
		if used > 0 {
			if used+2+len(name) > width {
				list.WriteByte('\n')
				used = 0
			} else {
				list.WriteString("  ")
				used += 2
			}
		}
		list.WriteString(name)
		used += len(name)
	}
	list.WriteByte('\n')
	return list.String()
}

func (s *ormSession) shell(ctx context.Context) error {
	interactive := ormTerminal(s.in)
	reader := bufio.NewReader(s.in)
	readLine := func() (string, error) { return reader.ReadString('\n') }
	var editor *term.Terminal
	if interactive && ormTerminal(s.diagnostic) {
		restore, err := enableShellOutput(s.diagnostic.(*os.File))
		if err != nil {
			return err
		}
		defer restore()
		editor = term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{s.in, s.diagnostic}, "orm> ")
		readLine = editor.ReadLine
	}
	// Read only after the previous command requests another line. On quit,
	// the reader has no outstanding read on the caller's terminal or pipe.
	type inputLine struct {
		text string
		err  error
	}
	read := make(chan struct{})
	lines := make(chan inputLine)
	done := make(chan struct{})
	defer func() {
		close(done)
		if closer, ok := s.in.(io.ReadCloser); ok && ctx.Err() != nil {
			_ = closer.Close()
		}
	}()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-read:
			}
			line, err := readLine()
			select {
			case <-done:
				return
			case lines <- inputLine{line, err}:
			}
			if err != nil {
				return
			}
		}
	}()
	nextLine := func(prefix string) (line inputLine) {
		if interactive {
			prompt := "orm> "
			if prefix != "" {
				prompt = "...> "
			}
			if editor != nil {
				restore, err := s.prepareShellPrompt(editor, prompt, prefix)
				if err != nil {
					return inputLine{err: err}
				}
				defer func() {
					if err := restore(); err != nil {
						line.err = err
					}
				}()
			} else if _, err := io.WriteString(s.diagnostic, prompt); err != nil {
				return inputLine{err: err}
			}
		}
		select {
		case <-ctx.Done():
			return inputLine{err: ctx.Err()}
		case read <- struct{}{}:
		}
		select {
		case <-ctx.Done():
			return inputLine{err: ctx.Err()}
		case line := <-lines:
			return line
		}
	}
	var continuation strings.Builder
	var scriptErr error
	for {
		line := nextLine(continuation.String())
		if ctx.Err() != nil {
			return nil
		}
		if line.err != nil && !errors.Is(line.err, io.EOF) {
			return line.err
		}
		if editor != nil && errors.Is(line.err, io.EOF) {
			fmt.Fprintln(s.diagnostic)
		}
		text := strings.TrimSpace(line.text)
		if strings.HasSuffix(text, `\`) {
			continuation.WriteString(strings.TrimSuffix(text, `\`))
			continuation.WriteByte(' ')
			if line.err != nil {
				return errors.New("incomplete command at end of input")
			}
			continue
		}
		if continuation.Len() > 0 {
			continuation.WriteString(text)
			text = continuation.String()
			continuation.Reset()
		}
		quit, err := s.shellCommand(ctx, text)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if _, writeErr := fmt.Fprintf(s.diagnostic, "shell: %v\n", err); writeErr != nil {
				return writeErr
			}
			if !interactive {
				scriptErr = errors.New("one or more shell commands failed")
			}
		}
		if quit || line.err != nil {
			return scriptErr
		}
	}
}
