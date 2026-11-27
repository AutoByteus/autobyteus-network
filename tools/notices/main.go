// Command notices writes the third-party notices of a built program: the license files of every module compiled
// into it (read from the binary's own build information), and Go's own. Tailscale's tsnet and its dependencies are
// BSD-licensed; their notices must travel with every copy of the program.
//
//	go run ./tools/notices <binary> > THIRD_PARTY_NOTICES.txt
package main

import (
	"debug/buildinfo"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

var licenseNames = []string{"LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "COPYING", "NOTICE", "PATENTS"}

func modCache() (string, error) {
	out, err := exec.Command("go", "env", "GOMODCACHE").Output()
	return strings.TrimSpace(string(out)), err
}

// escape is the module cache's case encoding (an upper-case letter becomes "!" and its lower case).
func escape(path string) string {
	var b strings.Builder
	for _, r := range path {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(r + ('a' - 'A'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func licenseFiles(dir string) []string {
	var found []string
	for _, name := range licenseNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			found = append(found, filepath.Join(dir, name))
		}
	}
	return found
}

func section(out *strings.Builder, title string, files []string) {
	fmt.Fprintf(out, "================================================================================\n%s\n================================================================================\n\n", title)
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		fmt.Fprintf(out, "--- %s ---\n\n%s\n\n", filepath.Base(file), strings.TrimSpace(string(text)))
	}
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: notices <binary>")
		os.Exit(2)
	}
	info, err := buildinfo.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cache, err := modCache()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Third-party notices for %s (built with %s)\n\n", info.Path, info.GoVersion)
	goLicense := filepath.Join(runtime.GOROOT(), "LICENSE")
	section(&out, "The Go programming language (standard library and runtime)", []string{goLicense})
	deps := info.Deps
	sort.Slice(deps, func(i, j int) bool { return deps[i].Path < deps[j].Path })
	missing := []string{}
	for _, dep := range deps {
		module := dep
		if dep.Replace != nil {
			module = dep.Replace
		}
		dir := filepath.Join(cache, escape(module.Path)+"@"+module.Version)
		files := licenseFiles(dir)
		if len(files) == 0 {
			missing = append(missing, module.Path+"@"+module.Version)
			continue
		}
		section(&out, module.Path+" "+module.Version, files)
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "no license file found for: %s\n", strings.Join(missing, ", "))
		os.Exit(1)
	}
	fmt.Print(out.String())
}
