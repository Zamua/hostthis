package main

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// A reference such as docs/spec/rooms.md "Private rooms" names a heading, or a
// bold lead-in, of that file, so moving a section cannot strand its readers.
func TestSpecReferencesResolve(t *testing.T) {
	files, err := exec.Command("git", "-C", "../..", "ls-files").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	wrap := regexp.MustCompile(`\n[ \t]*(//|#|\*)?[ \t]*`)
	ref := regexp.MustCompile("docs/(SPEC\\.md|spec/[a-z-]+\\.md)`?,? \\(?\"([^\"]{2,100})\"")
	spec := map[string]string{}
	for path := range strings.FieldsSeq(string(files)) {
		if strings.HasPrefix(path, "web/shells/") {
			continue
		}
		body, err := os.ReadFile("../../" + path)
		if err != nil {
			continue
		}
		for _, m := range ref.FindAllStringSubmatch(wrap.ReplaceAllString(string(body), " "), -1) {
			text, ok := spec[m[1]]
			if !ok {
				raw, err := os.ReadFile("../../docs/" + m[1])
				if err != nil {
					t.Errorf("%s: %v", path, err)
					continue
				}
				text = strings.Join(strings.Fields(string(raw)), " ")
				spec[m[1]] = text
			}
			name, _, _ := strings.Cut(m[2], " -> ")
			if !strings.Contains(text, "# "+name) && !strings.Contains(text, "**"+name) {
				t.Errorf("%s: docs/%s has no section %q", path, m[1], name)
			}
		}
	}
}
