package checks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/worker"
)

const (
	css       = "app/src/main/resources/static/app.css"
	home      = "app/src/main/resources/templates/home.html"
	js        = "app/src/main/resources/static/app.js"
	workspace = "[workspace]\nname = \"shop\"\ngroup = \"com.example\"\nversion = \"1\"\nthim = \"0.21.1\"\nmodules = "
)

// The checks of Thim's stylesheets, classes and ids read source files only, so no module has to compile.
func TestThimAssets(t *testing.T) {
	testkit.Home(t)
	pool := worker.NewPool(nil, 1)
	t.Cleanup(func() { pool.Close() })

	for _, c := range []struct {
		name    string
		config  string // of the app module's [thim]
		files   map[string]string
		reports []string // nothing means the check passes
		silent  []string // must not be reported
	}{
		{
			name:    "unused class",
			files:   map[string]string{css: ".used { color: green; }\n.dead { color: red; }\n", home: `<div class="used"></div>`},
			reports: []string{"Unused first-party CSS classes:", "dead (" + css + ")"},
			silent:  []string{"used (" + css},
		},
		{
			name:   "unused classes allowed",
			config: "fail_on_unused_css = false",
			files:  map[string]string{css: ".dead { color: red; }\n"},
		},
		{
			name: "classes used in another module and by prefix",
			files: map[string]string{
				css:  ".root-used { color: green; }\n.feature-used { color: blue; }\n.r-spark-1 { height: 1px; }\n.r-spark-2 { height: 2px; }\n",
				home: `<div class="root-used"></div>`,
				"feature/src/main/java/sample/Feature.java": `package sample; final class Feature { String css(int i) { return "feature-used r-spark-" + i; } }`,
			},
		},
		{
			name:    "runtime classes are exact",
			config:  `runtime_css_classes = ["external-widget__button"]`,
			files:   map[string]string{css: ".external-widget__button { color: green; }\n.external-widget__unused { color: red; }\n"},
			reports: []string{"external-widget__unused ("},
			silent:  []string{"external-widget__button ("},
		},
		{
			name: "a class in a comment is not used",
			files: map[string]string{
				css: ".line { color: red; }\n.block { color: red; }\n.html { color: red; }\n.live { color: red; }\n.r-positive { color: red; }\n",
				js:  "// \"line\"\n/* \"block\" */\nconst classes = `live ${index > 0 ? \"r-positive\" : \"\"}`;\n", home: "<!-- class=\"html\" -->",
			},
			reports: []string{"line (", "block (", "html ("},
			silent:  []string{"live (", "r-positive ("},
		},
		{
			name: "escaped selectors, comments and strings in CSS",
			files: map[string]string{
				css:  "/* .commented */\n.r-max-md\\:r-large, .plain:hover { content: \".not-a-selector\"; }\n",
				home: `<div class="r-max-md:r-large plain"></div>`,
			},
		},
		{
			name: "important",
			files: map[string]string{
				css:  "/* not this !important */\n.a { content: \"!important\"; }\n.b { display: none !important; }\n.c {\n    color: red ! IMPORTANT;\n}\n",
				home: `<div class="a b c"></div>`,
			},
			reports: []string{css + ":3", css + ":5"},
			silent:  []string{css + ":1", css + ":2"},
		},
		{
			name:   "unused ids",
			config: `runtime_ids = ["runtime-panel"]`,
			files: map[string]string{
				css:  "#used-id { color: #112233; }\n#runtime-panel { background: #fff; }\n#dead-id { color: #ff0000; }\n",
				home: `<div id="used-id"></div>`,
			},
			reports: []string{"Unused first-party CSS #id selectors:", "#dead-id (" + css + ")"},
			silent:  []string{"#used-id", "#runtime-panel", "#112233", "#fff"},
		},
		{
			name: "unused custom properties",
			files: map[string]string{
				css: ":root {\n--used-in-css: #111;\n--used-in-html: #222;\n--dead-var: #333;\n--wa-brand: #444;\n--tw-shadow: 0 0;\n}\n" +
					"/* var(--dead-var) */\n.card { color: var(--used-in-css); }\n",
				home: `<div class="card" style="background: var(--used-in-html)"></div>`,
			},
			reports: []string{"Unused first-party CSS custom properties:", "--dead-var (" + css + ")"},
			silent:  []string{"--used-in-css", "--used-in-html", "--wa-brand", "--tw-shadow"},
		},
		{
			name:   "unused custom properties allowed",
			config: "fail_on_unused_css_variables = false",
			files:  map[string]string{css: ":root { --dead-var: #333; }\n"},
		},
		{
			name: "new CSS syntax",
			files: map[string]string{
				css: "@view-transition { navigation: auto; }\n:root { --accent: #2e6ee8; }\n.chips { color: contrast-color(var(--accent)); }\n" +
					".chips a:navigation-source { view-transition-name: chip-title; }\n@supports named-feature(x) {\n.chips { overflow: auto clip; }\n}\n" +
					"@media (width > 40rem) {\n.chips { color: revert-rule; }\n}\n",
				home: `<div class="chips"><a href="/">Go</a></div>`,
			},
		},
		{
			name:   "external stylesheets",
			config: "external_css = [\"generated/tailwind.css\"]\nruntime_css_classes = [\"htmx-request\"]",
			files: map[string]string{
				"app/generated/tailwind.css": ".flex { display: flex; }\n.hover\\:underline:hover { text-decoration: underline; }\n",
				css:                          ".hero { padding: 1rem; }\n",
				home:                         "<div class=\"flex hover:underline hero htmx-request\"></div>\n<span class=\"ignored\" th:class=\"${dynamic}\"></span>",
			},
		},
		{
			name: "a class styled only in another module",
			files: map[string]string{
				css:                 ".own { color: red; }\n",
				home:                `<div class="own other-card"></div>`,
				"feature/smie.toml": "[thim]\nenabled = true\nfail_on_unused_css = false\n",
				"feature/src/main/resources/static/feature.css": ".other-card { display: block; }\n",
			},
			reports: []string{"Unstyled HTML classes:", "other-card (" + home + ":1)"},
		},
		{
			name:    "unstyled classes with checked prefixes",
			config:  "fail_on_unstyled_css = false\nchecked_css_class_prefixes = [\"r-\"]",
			files:   map[string]string{css: ".r-card { display: block; }\n", home: `<div class="r-card r-typo wa-stack"></div>`},
			reports: []string{"r-typo (" + home + ":1)"},
			silent:  []string{"wa-stack"},
		},
		{
			name:   "ids that exist",
			config: `runtime_ids = ["runtime-toast"]`,
			files: map[string]string{
				"app/src/main/resources/templates/layout.html": "<div id=\"main-panel\"></div>\n<div id=\"spinner\"></div>\n<div id=\"err-box\"></div>\n" +
					"<div id=\"menu-pop\" popover></div>\n<div th:id=\"|row-${item.id}|\"></div>\n<input th:field=\"*{email}\">\n",
				home: "<button hx-target=\"#main-panel\" hx-include=\"#email, closest form, [name='q']\" hx-indicator=\"#spinner\"\n" +
					"hx-status:422=\"swap:innerHTML target:#err-box\" popovertarget=\"menu-pop\">Go</button>\n" +
					"<button hx-target=\"this\" hx-indicator=\"closest .btn\">Local</button>\n<button hx-target=\"#row-42\">Prefix</button>\n" +
					"<button hx-target=\"#runtime-toast\">Runtime</button>\n",
				js: "const el = document.createElement('div');\nel.id = 'js-created';\nel.setAttribute('id', 'js-attr-id');\n" +
					"document.getElementById('js-created');\ndocument.querySelector('#js-attr-id');\ndocument.querySelector('#main-panel .nested');\n" +
					"document.querySelector('#main-panel:hover');\n// document.getElementById('commented-out')\n",
				"app/src/main/resources/static/vendor/third-party.js": "document.getElementById('vendor-missing-id');\n",
			},
		},
		{
			name: "broken ids",
			files: map[string]string{
				home: "<button hx-target=\"#missing-panel\">Go</button>\n<button popovertarget=\"missing-pop\">Open</button>\n",
				js:   "document.getElementById('missing-js-id');\ndocument.querySelector('#missing-qs-id');\n",
			},
			reports: []string{
				"Broken #id references:",
				"home.html:1 hx-target=\"#missing-panel\" -> #missing-panel",
				"home.html:2 popovertarget=\"missing-pop\" -> #missing-pop",
				"app.js:1 document.getElementById(\"missing-js-id\") -> #missing-js-id",
				"app.js:2 querySelector(\"#missing-qs-id\") -> #missing-qs-id",
			},
		},
		{
			name:   "broken ids allowed",
			config: "fail_on_broken_id_references = false",
			files:  map[string]string{home: `<button hx-target="#missing-panel">Go</button>`},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.Write(t, dir, map[string]string{
				"smie.toml":         workspace + `["app", "feature"]` + "\n",
				"app/smie.toml":     "[thim]\nenabled = true\n" + c.config + "\n",
				"feature/smie.toml": "",
			})
			testkit.Write(t, dir, c.files)
			proj, err := config.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			store, sc := cache.NewStore(), cache.LoadStatCache(dir)
			inputs := collectThimAssetInputs(proj)
			report := ""
			for _, err := range []error{
				runThimCssUsage(proj, inputs, store, sc, pool, true),
				runThimIdReferences(proj, inputs, store, sc, pool, true),
			} {
				if err != nil {
					report += err.Error() + "\n"
				}
			}
			if (report != "") != (len(c.reports) > 0) {
				t.Errorf("reported:\n%s", report)
			}
			for _, want := range c.reports {
				if !strings.Contains(report, want) {
					t.Errorf("does not report %q:\n%s", want, report)
				}
			}
			for _, not := range c.silent {
				if strings.Contains(report, not) {
					t.Errorf("reports %q:\n%s", not, report)
				}
			}
		})
	}
}

// Messages and icons are found in compiled code, so this needs a real build.
func TestThimMessagesAndIcons(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	icon := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 8 8"><path d="M0 0h8v8z"/></svg>` + "\n"
	dead := map[string]string{
		"app/src/main/resources/i18n/en/home.yaml":            "title: Home\nfrom_code: Used\ndead: Dead\n",
		"app/src/main/resources/templates/icons/arrow-up.svg": icon,
	}
	testkit.Write(t, dir, map[string]string{
		"smie.toml":     strings.Replace(workspace, "\"0.21.1\"", "\"0.21.1\"\nkotlin = \"2.5.20-Beta1\"\nksp = \"2.3.16\"", 1) + `["app"]` + "\n",
		"app/smie.toml": "[thim]\nenabled = true\nmodel_packages = [\"sample\"]\ngenerated_package = \"sample.generated\"\nmessages_name = \"Texts\"\n",
		"app/src/main/kotlin/sample/Home.kt": `package sample
data class HomePage(val icon: Icon)
fun pick() = Icon.STAR
fun text() = sample.generated.Texts.Home.fromCode()
`,
		home: `<html><body><h1 th:text="#{home.title}"></h1><ui:icon-check></ui:icon-check><ui:icon th:props="${icon}"></ui:icon></body></html>`,
		"app/src/main/resources/templates/icons/check.svg": icon,
		"app/src/main/resources/templates/icons/star.svg":  icon,
	})
	testkit.Write(t, dir, dead)
	run := func() string {
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		built, err := graph.Build(proj, graph.BuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !built.OK {
			t.Fatalf("the build failed: %+v", built.Modules["app"])
		}
		res, err := RunAll(proj, built, 2, false)
		if err != nil {
			t.Fatal(err)
		}
		report := ""
		for _, r := range res.Results {
			if r.Status == "failed" {
				report += r.Name + ": " + r.Error + "\n"
			}
		}
		return report
	}
	report := run()
	for _, want := range []string{"no template draws [arrow-up] with", "[home.dead]"} {
		if !strings.Contains(report, want) {
			t.Errorf("does not report %q:\n%s", want, report)
		}
	}
	testkit.Write(t, dir, map[string]string{"app/src/main/resources/i18n/en/home.yaml": "title: Home\nfrom_code: Used\n"})
	if err := os.Remove(filepath.Join(dir, "app/src/main/resources/templates/icons/arrow-up.svg")); err != nil {
		t.Fatal(err)
	}
	if report := run(); report != "" {
		t.Errorf("reports after removing both:\n%s", report)
	}
}

// A template may link to a controller in another module. The build reads its routes from compiled code.
func TestThimRoutesOfOtherModules(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	page := func(body string) map[string]string {
		return map[string]string{home: "<html><body>" + body + "</body></html>"}
	}
	testkit.Write(t, dir, map[string]string{
		"smie.toml":         strings.Replace(workspace, "\"0.21.1\"", "\"0.21.1\"\nkotlin = \"2.5.20-Beta1\"\nksp = \"2.3.16\"", 1) + `["app", "feature"]` + "\n",
		"feature/smie.toml": "deps = [\"org.springframework:spring-web:7.1.1\"]\nkotlin_args = [\"-java-parameters\"]\n",
		"feature/src/main/kotlin/feature/Quiz.kt": `package feature

import org.springframework.web.bind.annotation.*

@RequestMapping("/quiz")
class QuizController {
    @GetMapping("/{id}")
    fun show(
        @PathVariable id: Long,
        @RequestParam(required = false) page: Int?,
        @RequestParam(required = false) url: String?,
        @RequestParam(required = false) url_: String?,
        @RequestParam(required = false) tags: List<String>?,
        @RequestParam(required = false) uploads: List<org.springframework.web.multipart.MultipartFile>?,
    ): String = "ok"

    @PostMapping("/{id}/submit")
    fun submit(@PathVariable id: Long): String = "ok"
}
`,
		"app/smie.toml": "deps = [\":feature\", \"org.springframework:spring-web:7.1.1\"]\n\n[thim]\nenabled = true\nmodel_packages = [\"sample\"]\ngenerated_package = \"sample.generated\"\ngenerate_routes = true\n",
		"app/src/main/kotlin/sample/Home.kt": `package sample
data class HomePage(val quizId: Long)
fun link() = sample.generated.ThimRoutes.quiz(42, page = 1, url = "a/b", url_ = "c d", tags = listOf("x"))
fun action() = sample.generated.ThimRoutes.quizSubmit(42)
`,
	})
	build := func() (bool, string) {
		t.Helper()
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		built, err := graph.Build(proj, graph.BuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return built.OK, fmt.Sprintf("%+v", built.Modules["app"])
	}
	testkit.Write(t, dir, page(`<a th:href="@{/quiz/{id}(id=${quizId})}">Start</a><form th:action="@{/quiz/{id}/submit(id=${quizId})}" method="post"></form>`))
	if ok, report := build(); !ok {
		t.Fatalf("valid links fail:\n%s", report)
	}
	var routes string
	_ = filepath.WalkDir(filepath.Join(dir, ".smie"), func(path string, _ os.DirEntry, _ error) error {
		if filepath.Base(path) == "ThimRoutes.kt" {
			source, _ := os.ReadFile(path)
			routes = string(source)
		}
		return nil
	})
	if routes == "" || strings.Contains(routes, "uploads") {
		t.Errorf("an uploaded file is not part of a link, but the routes are:\n%s", routes)
	}
	for body, want := range map[string]string{
		`<a th:href="@{/quiz/{id}/missing(id=${quizId})}">Broken</a>`:         "THIM-URL-UNKNOWN-ROUTE",
		`<form th:action="@{/quiz/{id}(id=${quizId})}" method="post"></form>`: "THIM-URL-METHOD",
	} {
		testkit.Write(t, dir, page(body))
		if ok, report := build(); ok || !strings.Contains(report, want) {
			t.Errorf("%s: want %s, got ok=%v:\n%s", body, want, ok, report)
		}
	}
}
