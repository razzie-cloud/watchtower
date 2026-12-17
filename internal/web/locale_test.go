package web

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"golang.org/x/text/language"
)

func TestLanguageNegotiation(t *testing.T) {
	for _, tc := range []struct{ accept, want string }{
		{"", "en"}, {"zz", "en"}, {"hu-HU,en;q=0.5", "hu"},
		{"hu;q=0.4,en-GB;q=0.9", "en"}, {"hu;q=0,en;q=1", "en"},
	} {
		if got := SelectLanguage(tc.accept).Tag(); got != tc.want {
			t.Errorf("%q: got %s, want %s", tc.accept, got, tc.want)
		}
	}
	if got := Hungarian.T("Unknown source text"); got != "Unknown source text" {
		t.Fatal(got)
	}
	langs := Supported()
	langs[0] = Hungarian
	if Supported()[0] != English {
		t.Fatal("Supported exposed mutable registry")
	}
}

func TestAdditionalCatalog(t *testing.T) {
	files := fstest.MapFS{
		"locale/fr.json": &fstest.MapFile{Data: []byte(`{"Hello":"Bonjour"}`)},
		"locale/hu.json": &fstest.MapFile{Data: []byte(`{"Hello":"Szia"}`)},
	}
	loaded, langs, matching := loadCatalogs(files)
	for _, tc := range []struct{ accept, want string }{{"fr-CA", "Bonjour"}, {"hu-HU", "Szia"}} {
		_, index, _ := matching.Match(language.Make(tc.accept))
		if got := loaded[langs[index]]["Hello"]; got != tc.want {
			t.Fatalf("new catalog was not discovered: %q", got)
		}
	}
}

func TestInvalidCatalog(t *testing.T) {
	for _, data := range []string{`{`, `{}`, `{"Hello":""}`, `{"":"Szia"}`} {
		t.Run(data, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("invalid catalog accepted")
				}
			}()
			loadCatalogs(fstest.MapFS{"locale/hu.json": &fstest.MapFile{Data: []byte(data)}})
		})
	}
}

// Fail ordinary go test/CI if a translated UI literal loses catalog coverage.
func TestTranslationCoverage(t *testing.T) {
	englishKeys := catalogs[Hungarian]
	for lang, messages := range catalogs {
		for source := range englishKeys {
			if messages[source] == "" {
				t.Errorf("%s is missing %q", lang, source)
			}
		}
		for source := range messages {
			if englishKeys[source] == "" {
				t.Errorf("%s has an unknown source %q; keep catalogs in sync", lang, source)
			}
		}
	}
	calls := regexp.MustCompile(`\b(?:T|t|h)(?:\s+|\(\s*)("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')`)
	err := filepath.WalkDir("../..", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "docs", "licenses", "tests", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, "_test.go") || strings.Contains(name, ".min.") {
			return nil
		}
		switch filepath.Ext(name) {
		case ".go", ".html", ".js":
		default:
			return nil
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		for _, match := range calls.FindAllSubmatch(raw, -1) {
			var source string
			quoted := string(match[1])
			if quoted[0] == '\'' {
				quoted = strings.ReplaceAll(quoted[1:len(quoted)-1], `\'`, "'")
				quoted = `"` + strings.ReplaceAll(quoted, `"`, `\"`) + `"`
			}
			if json.Unmarshal([]byte(quoted), &source) != nil {
				continue
			}
			for lang, messages := range catalogs {
				if messages[source] == "" {
					t.Errorf("%s: %s is missing %q", name, lang, source)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
