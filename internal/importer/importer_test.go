package importer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
)

func TestImportConvertsOrReports(t *testing.T) {
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"settings.gradle.kts": `rootProject.name = "shop"
include("app", "core")
for (p in listOf("mac", "linux")) { include("native-$p") }
`,
		"build.gradle.kts": `allprojects {
    group = "com.example"
    version = "3.1.0"
}
`,
		"core/build.gradle.kts": `plugins { kotlin("jvm") }
dependencies {
    api("org.slf4j:slf4j-api:2.0.17")
    constraints { implementation("ch.qos.logback:logback-classic:1.6.10") }
}
tasks.register("generateThings") { doLast { } }
`,
		"app/build.gradle.kts": `plugins {
    kotlin("jvm")
    id("org.springframework.boot")
    id("com.example.unknown")
}
val credentials: Directory = rootProject.layout.projectDirectory.dir("dev-credentials")
val devEnvironment = mapOf(
    "KEY_FILE" to credentials.file("key.p12").asFile.absolutePath,
    "KEY_PEM" to credentials.file("key.pem").asFile.readText(),
)
tasks.named<BootRun>("bootRun") {
    environment("SPRING_PROFILES_ACTIVE", "dev")
    jvmArgs("-XX:+UseSerialGC", "-Xmx1g", "--enable-preview")
}
dependencies {
    implementation(project(":core"))
    implementation(kotlin("reflect"))
    for (p in listOf("mac", "linux")) {
        developmentOnly("com.example:native-$p:1.0")
    }
    testImplementation(gradleTestKit())
}
`,
		"native-mac/build.gradle.kts":   "",
		"native-linux/build.gradle.kts": "",
	})
	_, skipped, err := ImportGradle(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`app/build.gradle.kts: plugin com.example.unknown`,
		`app/build.gradle.kts: dependency testImplementation(gradleTestKit())`,
		`core/build.gradle.kts: dependency constraints { implementation("ch.qos.logback:logback-classic:1.6.10") }`,
		`core/build.gradle.kts: build logic: tasks.register("generateThings")`,
	}
	if strings.Join(skipped, "\n") != strings.Join(want, "\n") {
		t.Errorf("not converted:\n%s\nwant:\n%s", strings.Join(skipped, "\n"), strings.Join(want, "\n"))
	}

	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if proj.Group != "com.example" || proj.Version != "3.1.0" || len(proj.Modules) != 4 {
		t.Errorf("group %s, version %s, %d modules", proj.Group, proj.Version, len(proj.Modules))
	}
	app := proj.Modules["app"]
	if got := strings.Join(app.DevMaven, " "); got != "com.example:native-mac:1.0 com.example:native-linux:1.0" {
		t.Errorf("dev deps = %s", got)
	}
	if got := strings.Join(app.Dev.JVMArgs, " "); got != "-XX:+UseSerialGC -Xmx1g" {
		t.Errorf("jvm args = %s", got)
	}
	if app.Dev.Env["KEY_FILE"] != "$ROOT/dev-credentials/key.p12" || app.Dev.Env["KEY_PEM"] != "@$ROOT/dev-credentials/key.pem" {
		t.Errorf("env = %v", app.Dev.Env)
	}
	if app.Dev.Env["SPRING_PROFILES_ACTIVE"] != "dev" {
		t.Errorf("env = %v", app.Dev.Env)
	}
	if got := strings.Join(app.MavenDeps, " "); !strings.Contains(got, "org.jetbrains.kotlin:kotlin-reflect:") {
		t.Errorf("deps = %s", got)
	}
}

func TestPathInModuleOrWorkspace(t *testing.T) {
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml":           "[workspace]\nname = \"x\"\nmodules = [\"app\"]\n",
		"app/smie.toml":       "",
		"app/own/a.sql":       "",
		"db/migration/V1.sql": "",
	})
	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.EvalSymlinks(proj.RootDir)
	for in, want := range map[string]string{
		"own":                "app/own",
		"db/migration":       "db/migration",
		"$ROOT/db/migration": "db/migration",
		"missing":            "app/missing",
	} {
		got := proj.Path(proj.Modules["app"], in)
		if real, err := filepath.EvalSymlinks(got); err == nil {
			got = real
		} else {
			got = strings.Replace(got, proj.RootDir, root, 1)
		}
		if got != filepath.Join(root, want) {
			t.Errorf("Path(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestImportKeepsVevVerificationSettings(t *testing.T) {
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"settings.gradle.kts": "rootProject.name = \"shop\"\ninclude(\"app\")\n",
		"build.gradle.kts":    "allprojects { group = \"com.example\" }\n",
		"app/build.gradle.kts": `plugins { id("no.beint.vev") }
tasks.named<no.beint.vev.gradle.VerifyCallGraph>("verifyVevCallGraph") {
    packagePrefixes.set(setOf("com.example"))
    tenantBinders.set(setOf("com.example.Tenant.with"))
    brandNew.set(true)
}
`,
	})
	_, skipped, err := ImportGradle(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(skipped, "\n"); !strings.Contains(got, "verifyVevCallGraph setting brandNew") || strings.Contains(got, "packagePrefixes") {
		t.Errorf("report: %s", got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "app", "smie.toml"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{"call_graph_packages = [\n  \"com.example\",", "tenant_binders = [\n  \"com.example.Tenant.with\","} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
}

func TestImportKeepsPgwaySettings(t *testing.T) {
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"settings.gradle.kts": `include("db")
`,
		"gradle/libs.versions.toml": `[versions]
pgway = "3.2.4"
[plugins]
pgway = { id = "no.beint.pgway", version.ref = "pgway" }
`,
		"db/build.gradle.kts": `plugins { alias(libs.plugins.pgway) }
pgway {
    schema.set("shop")
    forbidExplicitNames.set(true)
}
`,
	})
	if _, _, err := ImportGradle(dir, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "db/smie.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`schema = "shop"`, "forbid_explicit_names = true"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
}
