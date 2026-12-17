package mcpfs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

const searchUsage = `Usage: search [--tools] [--resources] [--skills] [--] QUERY
Search names and descriptions for a case-insensitive literal substring.
Print matching paths relative to the mount root.
For Dyna CLI subcommands, run: dyna commands QUERY`

// Embed only the merged view in comments, after exec. Help and search run
// entirely in the box, with no engine call or resource reads.
func searchScript(driver string, root *entry) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "#!/bin/bash\nexec %s search --index \"$0\" \"$@\"\n", driver)
	enc := json.NewEncoder(&b)
	var visit func(ns, p string, e *entry)
	visit = func(ns, p string, e *entry) {
		display, name, desc := path.Base(p), e.name, e.description
		switch {
		case ns == "skills" && e.resource != nil && strings.HasSuffix(e.resource.URI, "/SKILL.md"):
			display = path.Base(path.Dir(p))
			name = e.resource.SkillName
			if name == "" {
				name = path.Base(strings.TrimSuffix(e.resource.URI, "/SKILL.md"))
			}
			desc = e.resource.SkillDescription
			if desc == "" {
				desc = e.resource.Description
			}
		case ns == "resources" && e.resource != nil:
			name, desc = e.resource.Name, e.resource.Description
			if name == "" {
				name = e.resource.URI
			}
		}
		if name != "" {
			b.WriteByte('#')
			_ = enc.Encode([2]string{p, strings.ToLower(display + "\x00" + name + "\x00" + desc)})
		}
		for _, key := range slices.Sorted(maps.Keys(e.children)) {
			visit(ns, p+"/"+key, e.children[key])
		}
	}
	for _, ns := range namespaces {
		if dir := root.children[ns]; dir != nil {
			visit(ns, ns, dir)
		}
	}
	return b.Bytes()
}

// Search handles argv after `dyna mcp search`: optional `--index`, the mounted script path,
// then its user arguments. Results follow namespace and directory order.
func Search(args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "--index" {
		args = args[1:]
	}
	if len(args) == 0 {
		return errors.New(searchUsage)
	}
	script, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer script.Close()
	return searchReader(script, args[1:], stdout)
}

// SearchServers searches an engine-authorized slice of servers using the exact same
// namespace layout, query rules, and output format as the mounted /box/mcp/search script.
func SearchServers(servers []Server, args []string, stdout io.Writer) error {
	snap, _ := catalog("dyna mcp", servers, nil)
	return searchReader(bytes.NewReader(searchScript("dyna mcp", snap.root)), args, stdout)
}

func searchReader(script io.Reader, args []string, stdout io.Writer) error {
	selected := make(map[string]bool)
	options := true
	var query string
	for _, arg := range args {
		if options {
			switch arg {
			case "--help", "-h":
				_, err := fmt.Fprintln(stdout, searchUsage)
				return err
			case "--":
				options = false
				continue
			case "--tools", "--skills", "--resources":
				selected[arg[2:]] = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return fmt.Errorf("unknown search option %s\n%s", arg, searchUsage)
			}
		}
		if query != "" || arg == "" {
			return errors.New(searchUsage)
		}
		query = strings.ToLower(arg)
	}
	if query == "" {
		return errors.New(searchUsage)
	}
	lines := bufio.NewScanner(script)
	lines.Buffer(nil, 64<<20)
	for lines.Scan() {
		line := lines.Bytes()
		if !bytes.HasPrefix(line, []byte("#[")) {
			continue
		}
		var row [2]string
		if err := json.Unmarshal(line[1:], &row); err != nil {
			return err
		}
		ns, _, _ := strings.Cut(row[0], "/")
		if (len(selected) == 0 || selected[ns]) && strings.Contains(row[1], query) {
			if _, err := fmt.Fprintln(stdout, row[0]); err != nil {
				return err
			}
		}
	}
	return lines.Err()
}
