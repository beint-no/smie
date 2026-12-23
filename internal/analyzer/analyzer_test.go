package analyzer_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/analyzer"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/worker"
)

func compileJavaFixtures(t *testing.T, files map[string]string) (rootDir, classesDir string) {
	t.Helper()
	rootDir = t.TempDir()
	srcRoot := filepath.Join(rootDir, "src", "main", "java")
	classesDir = filepath.Join(rootDir, "build", "classes", "java", "main")
	if err := os.MkdirAll(classesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var javaFiles []string
	for rel, content := range files {
		p := filepath.Join(srcRoot, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		javaFiles = append(javaFiles, p)
	}
	// Create a minimal build.gradle.kts so Gradle auto-discovery works seamlessly too
	if err := os.WriteFile(filepath.Join(rootDir, "build.gradle.kts"), []byte("// test fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := worker.NewPool(nil, 2)
	defer p.Close()
	resp, err := p.Compile(worker.CompileRequest{
		JavaFiles: javaFiles,
		OutDir:    classesDir,
	})
	if err != nil {
		t.Fatalf("compile fixtures: %v", err)
	}
	if !resp.OK {
		t.Fatalf("javac failed: %s %+v", resp.Error, resp.Diagnostics)
	}
	return rootDir, classesDir
}

func findByRule(findings []analyzer.Finding, rule string) []analyzer.Finding {
	var out []analyzer.Finding
	for _, f := range findings {
		if f.Rule == rule {
			out = append(out, f)
		}
	}
	return out
}

func hasSymbol(findings []analyzer.Finding, substr string) bool {
	for _, f := range findings {
		if strings.Contains(f.Symbol, substr) || strings.Contains(f.Message, substr) {
			return true
		}
	}
	return false
}

// ===== 1. Bytecode Rules (Java Fixtures via JDK 27 SmieWorker) =====

func TestBytecodeRules_SecuritySelfInvocationAndAuthorityHierarchy(t *testing.T) {
	t.Setenv("SMIE_NO_DAEMON", "1")
	rootDir, _ := compileJavaFixtures(t, map[string]string{
		// Minimal Spring & ReAI security annotations + AuthorityHierarchy marker
		"org/springframework/stereotype/Service.java": `
package org.springframework.stereotype;
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @Target(ElementType.TYPE) public @interface Service {}`,
		"org/springframework/web/bind/annotation/RestController.java": `
package org.springframework.web.bind.annotation;
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @Target(ElementType.TYPE) public @interface RestController {}`,
		"org/springframework/security/access/prepost/PreAuthorize.java": `
package org.springframework.security.access.prepost;
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @Target({ElementType.METHOD, ElementType.TYPE}) public @interface PreAuthorize { String value(); }`,
		"no/reai/sec/AuthorityHierarchy.java": `
package no.reai.sec;
public final class AuthorityHierarchy {}`,
		"no/reai/sec/RequireLedgerReadPermission.java": `
package no.reai.sec;
import java.lang.annotation.*;
import org.springframework.security.access.prepost.PreAuthorize;
@Retention(RetentionPolicy.RUNTIME) @Target({ElementType.METHOD, ElementType.TYPE})
@PreAuthorize("hasAuthority('tenant:ledger:read')")
public @interface RequireLedgerReadPermission {}`,
		"no/reai/sec/RequireLedgerWritePermission.java": `
package no.reai.sec;
import java.lang.annotation.*;
import org.springframework.security.access.prepost.PreAuthorize;
@Retention(RetentionPolicy.RUNTIME) @Target({ElementType.METHOD, ElementType.TYPE})
@PreAuthorize("hasAuthority('tenant:ledger:write')")
public @interface RequireLedgerWritePermission {}`,
		"no/reai/sec/RequireBankWritePermission.java": `
package no.reai.sec;
import java.lang.annotation.*;
import org.springframework.security.access.prepost.PreAuthorize;
@Retention(RetentionPolicy.RUNTIME) @Target({ElementType.METHOD, ElementType.TYPE})
@PreAuthorize("hasAuthority('tenant:bank:write')")
public @interface RequireBankWritePermission {}`,
		"no/reai/sec/RequireTenantWritePermission.java": `
package no.reai.sec;
import java.lang.annotation.*;
import org.springframework.security.access.prepost.PreAuthorize;
@Retention(RetentionPolicy.RUNTIME) @Target({ElementType.METHOD, ElementType.TYPE})
@PreAuthorize("hasAuthority('tenant:write')")
public @interface RequireTenantWritePermission {}`,

		// Confirmed false positive from AGENTS.md: unguarded inherited helper ContextAwareApi
		"no/reai/api/ContextAwareApi.java": `
package no.reai.api;
public abstract class ContextAwareApi {
    public int currentTenantId() { return 42; }
}`,
		"no/reai/api/TaxDebtApi.java": `
package no.reai.api;
import no.reai.sec.*;
import org.springframework.web.bind.annotation.RestController;
@RestController
@RequireLedgerReadPermission
public class TaxDebtApi extends ContextAwareApi {
    @RequireBankWritePermission
    public int createPayment() {
        // Must NOT be flagged: inherited ContextAwareApi helper has no guard
        return currentTenantId();
    }
    @RequireLedgerWritePermission
    public void writeAndRead() {
        // Must NOT be flagged: AuthorityHierarchy implies ledger:write -> ledger:read
        readLedger();
    }
    public void readLedger() {}
}`,

		// True positives: direct self-invocation, via private helper, via lambda, non-implied global perm, and private @PreAuthorize
		"no/reai/svc/LeakySvc.java": `
package no.reai.svc;
import no.reai.sec.*;
import org.springframework.stereotype.Service;
@Service
public class LeakySvc {
    public void unguardedEntry() {
        helperToGuarded();
    }
    private void helperToGuarded() {
        Runnable r = () -> secretWrite();
        r.run();
    }
    @RequireLedgerWritePermission
    public void secretWrite() {}

    @RequireTenantWritePermission
    public void createTenantCallingLedger() {
        // tenant:write does NOT imply tenant:ledger:read -> MUST FLAG!
        readLedgerOnly();
    }
    @RequireLedgerReadPermission
    public void readLedgerOnly() {}

    @RequireLedgerWritePermission
    private void privatePreAuthorizeBug() {}
}`,
	})

	rep, err := analyzer.Run(analyzer.Options{
		Dir:   rootDir,
		Rules: []string{"security-self-invocation"},
	})
	if err != nil {
		t.Fatalf("analyze failed: %v", err)
	}
	hits := findByRule(rep.Findings, "security-self-invocation")

	// True positives MUST be caught
	if !hasSymbol(hits, "LeakySvc.unguardedEntry->secretWrite") {
		t.Errorf("expected security-self-invocation for unguardedEntry -> helper -> lambda -> secretWrite, got: %+v", hits)
	}
	if !hasSymbol(hits, "LeakySvc.createTenantCallingLedger->readLedgerOnly") {
		t.Errorf("expected security-self-invocation for tenant:write -> tenant:ledger:read, got: %+v", hits)
	}
	if !hasSymbol(hits, "LeakySvc.privatePreAuthorizeBug") {
		t.Errorf("expected security-self-invocation for @PreAuthorize on private method, got: %+v", hits)
	}

	// Confirmed false positives MUST stay silent
	if hasSymbol(hits, "TaxDebtApi") {
		t.Errorf("false positive on TaxDebtApi (ContextAwareApi / AuthorityHierarchy): %+v", hits)
	}
}

func TestBytecodeRules_CoreDefectRulesAndFalsePositives(t *testing.T) {
	t.Setenv("SMIE_NO_DAEMON", "1")
	rootDir, _ := compileJavaFixtures(t, map[string]string{
		"org/springframework/boot/autoconfigure/SpringBootApplication.java": `
package org.springframework.boot.autoconfigure;
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @Target(ElementType.TYPE) public @interface SpringBootApplication {}`,
		"org/springframework/stereotype/Service.java": `
package org.springframework.stereotype;
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @Target(ElementType.TYPE) public @interface Service {}`,
		"jakarta/annotation/Generated.java": `
package jakarta.annotation;
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @Target(ElementType.TYPE) public @interface Generated { String[] value(); }`,

		// App entrypoint + exercises all defect rules & false-positive guards
		"app/DemoApp.java": `
package app;
import org.springframework.boot.autoconfigure.SpringBootApplication;
@SpringBootApplication
public class DemoApp {
    public static void main(String[] args) {
        new Defects().runAll();
        new GoodCode().runAll();
        new EqualsOnly(1).equals(null);
        new HashOnly().hashCode();
        new BothEqHash(1).equals(null);
        new BeanWithDeps(new RepoA(), new RepoB()).work();
    }
}`,
		"app/RepoA.java":               `package app; public class RepoA { public String load(int id) { return "a" + id; } }`,
		"app/RepoB.java":               `package app; public class RepoB { public String load(int id) { return "b" + id; } }`,
		"app/DeadHelperClass.java":     `package app; public class DeadHelperClass { public void neverCalled() {} }`,
		"app/StatusEnum.java":          `package app; public enum StatusEnum { ACTIVE, INCOMPLETE_RETURN }`,
		"app/UsedByGeneratedOnly.java": `package app; public class UsedByGeneratedOnly { public static void ping() {} }`,
		"app/GeneratedCaller.java": `
package app;
import jakarta.annotation.Generated;
@Generated("thim")
public class GeneratedCaller {
    public void render() { UsedByGeneratedOnly.ping(); }
}`,

		// Rule 3: unused-injected-dependency
		"app/BeanWithDeps.java": `
package app;
import org.springframework.stereotype.Service;
@Service
public class BeanWithDeps {
    private final RepoA usedRepo;
    private final RepoB unusedRepo;
    public BeanWithDeps(RepoA usedRepo, RepoB unusedRepo) {
        this.usedRepo = usedRepo;
        this.unusedRepo = unusedRepo;
    }
    public String work() {
        // Read usedRepo via lambda to prove inner/lambda reads count as used!
        java.util.function.Supplier<String> s = () -> usedRepo.load(1);
        return s.get();
    }
}`,

		// Rule 7: equals-hashcode-mismatch
		"app/EqualsOnly.java": `
package app;
public class EqualsOnly {
    private final int v;
    public EqualsOnly(int v) { this.v = v; }
    @Override public boolean equals(Object o) { return o instanceof EqualsOnly e && e.v == v; }
}`,
		"app/HashOnly.java": `
package app;
public class HashOnly {
    @Override public int hashCode() { return 42; }
}`,
		"app/BothEqHash.java": `
package app;
public class BothEqHash {
    private final int v;
    public BothEqHash(int v) { this.v = v; }
    @Override public boolean equals(Object o) { return o instanceof BothEqHash e && e.v == v; }
    @Override public int hashCode() { return v; }
}`,

		// Rules 5, 6, 8, 9, 10, 11, 12, 13 true positives
		"app/Defects.java": `
package app;
import java.io.*;
import java.math.BigDecimal;
import java.time.LocalDate;
import java.util.*;
public class Defects {
    private final Object lock = new Object();
    private final RepoA repo = new RepoA();
    private int neverReadField = 0;

    public void runAll() {
        neverReadField = 1;
        badBigDecimal();
        badPureReturn();
        badBoxedEq(Integer.valueOf(1000), Integer.valueOf(1000));
        badInterrupted();
        badSyncSleep();
        try { badUnclosed(new File("/tmp/x")); } catch (Exception ignored) {}
        badUnusedCallVar();
        badDupCollections();
    }
    public BigDecimal badBigDecimal() {
        return new BigDecimal(0.1);
    }
    public void badPureReturn() {
        BigDecimal x = BigDecimal.ONE;
        x.add(BigDecimal.TEN);
        " hello ".trim();
        LocalDate.now().plusDays(1);
    }
    public boolean badBoxedEq(Integer a, Integer b) {
        return a == b;
    }
    public void badInterrupted() {
        try {
            Thread.sleep(1);
        } catch (InterruptedException e) {
            System.err.println(e.getMessage());
        }
    }
    public void badSyncSleep() {
        synchronized (lock) {
            try { Thread.sleep(1); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
        }
    }
    public byte[] badUnclosed(File f) throws IOException {
        FileInputStream fis = new FileInputStream(f);
        return fis.readAllBytes();
    }
    public void badUnusedCallVar() {
        String redundantDbLookup = repo.load(99);
    }
    public void badDupCollections() {
        Set<String> s = Set.of("alpha", "beta", "alpha");
        Map<String, Integer> m = Map.of("k1", 1, "k2", 2, "k1", 3);
        if (s.size() + m.size() < 0) throw new IllegalStateException();
    }
    private void deadPrivateMethod() {}
}`,

		// Confirmed false positives from AGENTS.md -> MUST ALL STAY SILENT
		"app/GoodCode.java": `
package app;
import java.io.*;
import java.math.BigDecimal;
import java.time.LocalDate;
import java.util.*;
import java.util.zip.GZIPInputStream;
public class GoodCode {
    private final Object lock = new Object();
    public static final String INLINED_CONST = "const";
    private final RepoA repo = new RepoA();

    public void runAll() {
        goodBigDecimal();
        goodPureReturn();
        goodStringIdentity("raw", "raw");
        goodNullCheck(Integer.valueOf(5));
        goodInterruptedRestore();
        goodSyncGzipOnByteArray(new byte[0]);
        goodClosedStream();
        goodUsedCallVar();
        goodUniqueCollections();
    }
    public BigDecimal goodBigDecimal() { return BigDecimal.valueOf(0.1); }
    public String goodPureReturn() {
        BigDecimal x = BigDecimal.ONE.add(BigDecimal.TEN);
        LocalDate d = LocalDate.now().plusDays(1);
        return (" hi ".trim()) + x + d;
    }
    // Confirmed FP in AGENTS.md: String referential equality fast path (decoded !== raw)
    public boolean goodStringIdentity(String decoded, String raw) {
        return decoded != raw;
    }
    public boolean goodNullCheck(Integer x) { return x == null; }
    public void goodInterruptedRestore() {
        try {
            Thread.sleep(1);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }
    // Confirmed FP in AGENTS.md: GZIPInputStream over ByteArrayInputStream is NOT blocking I/O
    public byte[] goodSyncGzipOnByteArray(byte[] data) {
        synchronized (lock) {
            try (GZIPInputStream gz = new GZIPInputStream(new ByteArrayInputStream(data))) {
                return gz.readAllBytes();
            } catch (IOException e) {
                return data;
            }
        }
    }
    public byte[] goodClosedStream() {
        ByteArrayOutputStream baos = new ByteArrayOutputStream();
        baos.write(1);
        return baos.toByteArray();
    }
    public String goodUsedCallVar() {
        String used = repo.load(7);
        return used;
    }
    public int goodUniqueCollections() {
        Set<String> s = Set.of("alpha", "beta");
        Map<String, Integer> m = Map.of("k1", 1, "k2", 2);
        return s.size() + m.size();
    }
}`,
	})

	rep, err := analyzer.Run(analyzer.Options{Dir: rootDir})
	if err != nil {
		t.Fatalf("analyze failed: %v", err)
	}

	// Verify EVERY bytecode rule catches its true positives
	assertRuleHas := func(rule, substr string) {
		t.Helper()
		hits := findByRule(rep.Findings, rule)
		if !hasSymbol(hits, substr) {
			t.Errorf("rule %s: expected match containing %q, got %+v", rule, substr, hits)
		}
	}
	assertRuleNotHas := func(rule, substr string) {
		t.Helper()
		hits := findByRule(rep.Findings, rule)
		if hasSymbol(hits, substr) {
			t.Errorf("rule %s: unexpected false positive containing %q in %+v", rule, substr, hits)
		}
	}

	assertRuleHas("bigdecimal-double-constructor", "Defects.badBigDecimal")
	assertRuleNotHas("bigdecimal-double-constructor", "GoodCode")

	assertRuleHas("ignored-pure-return", "BigDecimal.add")
	assertRuleHas("ignored-pure-return", "String.trim")
	assertRuleHas("ignored-pure-return", "LocalDate.plusDays")
	assertRuleNotHas("ignored-pure-return", "GoodCode")

	assertRuleHas("boxed-reference-equality", "Defects.badBoxedEq")
	assertRuleNotHas("boxed-reference-equality", "GoodCode")

	assertRuleHas("swallowed-interrupted-exception", "Defects.badInterrupted")
	assertRuleNotHas("swallowed-interrupted-exception", "GoodCode")

	assertRuleHas("virtual-thread-pinning", "Defects.badSyncSleep")
	assertRuleNotHas("virtual-thread-pinning", "GoodCode")

	assertRuleHas("unclosed-resource", "Defects.badUnclosed")
	assertRuleNotHas("unclosed-resource", "GoodCode")

	assertRuleHas("unused-call-variable", "redundantDbLookup")
	assertRuleNotHas("unused-call-variable", "GoodCode")

	assertRuleHas("duplicate-collection-arg", `"alpha"`)
	assertRuleHas("duplicate-collection-arg", `"k1"`)
	assertRuleNotHas("duplicate-collection-arg", "GoodCode")

	assertRuleHas("equals-hashcode-mismatch", "EqualsOnly")
	assertRuleHas("equals-hashcode-mismatch", "HashOnly")
	assertRuleNotHas("equals-hashcode-mismatch", "BothEqHash")

	assertRuleHas("unused-injected-dependency", "BeanWithDeps.unusedRepo")
	assertRuleNotHas("unused-injected-dependency", "BeanWithDeps.usedRepo")

	assertRuleHas("unused-symbol", "DeadHelperClass")
	assertRuleHas("unused-symbol", "Defects.deadPrivateMethod")
	assertRuleHas("unused-symbol", "Defects.neverReadField")
	assertRuleNotHas("unused-symbol", "StatusEnum")
	assertRuleNotHas("unused-symbol", "UsedByGeneratedOnly")
	assertRuleNotHas("unused-symbol", "GeneratedCaller")
	assertRuleNotHas("unused-symbol", "INLINED_CONST")
	assertRuleNotHas("unused-symbol", "BeanWithDeps.unusedRepo") // must NOT double-report Rule 3 in Rule 2!
}

// ===== 2. Kotlin Source Rules (14, 15, 16) =====

func TestKotlinSourceRules_TruePositivesAndFalsePositiveGuards(t *testing.T) {
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"build.gradle.kts": "// test\n",
		"src/main/kotlin/demo/Sample.kt": `package demo

import java.math.BigDecimal
import java.time.Instant
import java.time.LocalDate
import java.time.LocalDate as MyDate
import java.util.UUID
import java.util.UUID
import java.util.Currency
import java.io.IOException
import kotlin.math.*
import demo.ops.getValue
import demo.ext.myExt
import org.springframework.beans.factory.annotation.Value
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Configuration
import org.springframework.http.client.SimpleClientHttpRequestFactory

/**
 * Uses [Currency] in KDoc link and @throws IOException.
 */
@Configuration
class BadCfg(
    @Value("\${app.name}") val appName: String,
    @param:Value("\${app.ok}") val okName: String,
) {
    @Bean
    fun client() = SimpleClientHttpRequestFactory()
}

@Configuration(proxyBeanMethods = false)
class GoodCfg {
    @Bean
    fun okBean(): String = "ok"
}

@Configuration
class InterBeanCfg {
    @Bean
    fun first(): String = "a"

    @Bean
    fun second(): String = first() + "b"
}

fun demoLogic(flag: Boolean, nullableFlag: Boolean?, items: List<String>, tenant: Any?) {
    // True positives for simplify-boolean-constant
    if (flag == true) println("a")
    if (items.isEmpty() == false) println("b")
    if (!flag != true) println("c")
    if ((items.size > 0) == true) println("d")

    // Confirmed false positives -> MUST STAY SILENT
    if (nullableFlag == true) println("e")
    if (tenant?.equals(items) == true) println("f")
    val unknown = items.firstOrNull()
    if (unknown?.isEmpty() == false) println("g")

    // Empty catch without comment -> MUST FLAG
    try {
        val x = UUID.randomUUID()
        val y = "$BigDecimal and ${Instant.now()}"
        val z = x.myExt()
        println(y + z)
    } catch (e: Exception) {
    }

    // Empty catch WITH comment -> MUST STAY SILENT
    try {
        println("safe")
    } catch (_: Exception) {
        // intentionally ignored during shutdown
    }
}
`,
	})

	rep, err := analyzer.Run(analyzer.Options{
		Dir:   dir,
		Rules: []string{"unused-import", "simplify-boolean-constant", "spring-config-smell"},
	})
	if err != nil {
		t.Fatalf("analyze failed: %v", err)
	}

	// Rule 14: unused-import
	impHits := findByRule(rep.Findings, "unused-import")
	if !hasSymbol(impHits, "java.time.LocalDate") {
		t.Errorf("expected unused-import for LocalDate / MyDate, got: %+v", impHits)
	}
	if !hasSymbol(impHits, "Duplicate import 'java.util.UUID'") {
		t.Errorf("expected duplicate import finding for UUID, got: %+v", impHits)
	}
	for _, kept := range []string{"BigDecimal", "Instant", "Currency", "IOException", "getValue", "myExt", "kotlin.math"} {
		if hasSymbol(impHits, kept) {
			t.Errorf("false positive unused-import for %q in %+v", kept, impHits)
		}
	}

	// Rule 15: simplify-boolean-constant
	boolHits := findByRule(rep.Findings, "simplify-boolean-constant")
	if len(boolHits) != 4 {
		t.Errorf("expected exactly 4 simplify-boolean-constant findings, got %d: %+v", len(boolHits), boolHits)
	}
	if hasSymbol(boolHits, "nullableFlag") || hasSymbol(boolHits, "tenant") || hasSymbol(boolHits, "unknown") {
		t.Errorf("false positive simplify-boolean-constant on nullable chain: %+v", boolHits)
	}

	// Rule 16: spring-config-smell
	springHits := findByRule(rep.Findings, "spring-config-smell")
	if !hasSymbol(springHits, "@Value:appName") {
		t.Errorf("expected plain @Value finding for appName, got: %+v", springHits)
	}
	if hasSymbol(springHits, "okName") {
		t.Errorf("false positive on @param:Value okName: %+v", springHits)
	}
	if !hasSymbol(springHits, "BadCfg") {
		t.Errorf("expected @Configuration without proxyBeanMethods=false for BadCfg, got: %+v", springHits)
	}
	if hasSymbol(springHits, "GoodCfg") || hasSymbol(springHits, "InterBeanCfg") {
		t.Errorf("false positive @Configuration on GoodCfg/InterBeanCfg: %+v", springHits)
	}
	if !hasSymbol(springHits, "SimpleClientHttpRequestFactory") {
		t.Errorf("expected SimpleClientHttpRequestFactory finding, got: %+v", springHits)
	}
	emptyCatches := 0
	for _, f := range springHits {
		if f.Symbol == "catch" {
			emptyCatches++
		}
	}
	if emptyCatches != 1 {
		t.Errorf("expected exactly 1 empty catch finding (commented catch must be silent), got %d: %+v", emptyCatches, springHits)
	}
}

// ===== 3. Multiset Diff, Filtering & Fail-On =====

func TestMultisetDiff_LineNumberInvariant(t *testing.T) {
	prev := &analyzer.Report{
		Findings: []analyzer.Finding{
			{Rule: "unused-import", Severity: "warning", File: "a/Foo.kt", Line: 5, Symbol: "java.util.Date", Message: "Unused import 'java.util.Date'"},
			{Rule: "unused-import", Severity: "warning", File: "a/Bar.kt", Line: 3, Symbol: "java.io.File", Message: "Unused import 'java.io.File'"},
		},
	}
	// Shift Foo.kt from line 5 -> line 25 (must NOT count as added/removed!), fix Bar.kt, add a new Baz.kt finding
	curr := &analyzer.Report{
		Findings: []analyzer.Finding{
			{Rule: "unused-import", Severity: "warning", File: "a/Foo.kt", Line: 25, Symbol: "java.util.Date", Message: "Unused import 'java.util.Date'"},
			{Rule: "bigdecimal-double-constructor", Severity: "error", File: "a/Baz.kt", Line: 12, Symbol: "Baz.calc", Message: "BigDecimal(double) error"},
		},
	}

	diff := analyzer.ComputeDiff(prev, curr)
	if diff.AddedCount != 1 || diff.RemovedCount != 1 {
		t.Fatalf("expected added=1 removed=1, got added=%d removed=%d (%+v)", diff.AddedCount, diff.RemovedCount, diff)
	}
	if diff.Added[0].Rule != "bigdecimal-double-constructor" {
		t.Errorf("unexpected added finding: %+v", diff.Added[0])
	}
	if diff.Removed[0].File != "a/Bar.kt" {
		t.Errorf("unexpected removed finding: %+v", diff.Removed[0])
	}
}

func TestExplicitClassesAndFailOn(t *testing.T) {
	t.Setenv("SMIE_NO_DAEMON", "1")
	rootDir, classesDir := compileJavaFixtures(t, map[string]string{
		"demo/Calc.java": `
package demo;
import java.math.BigDecimal;
public class Calc {
    public BigDecimal bad() { return new BigDecimal(0.2); }
}`,
	})

	rep, err := analyzer.Run(analyzer.Options{
		Dir:         rootDir,
		ClassInputs: []string{classesDir},
		Rules:       []string{"bigdecimal-double-constructor"},
		FailOn:      "error",
	})
	if err != nil {
		t.Fatalf("analyze --classes failed: %v", err)
	}
	if rep.Mode != "classes" {
		t.Errorf("expected mode=classes, got %q", rep.Mode)
	}
	if rep.OK {
		t.Errorf("expected OK=false with --fail-on error when BigDecimal(double) error exists")
	}
	if rep.Counts.Error != 1 {
		t.Errorf("expected 1 error, got %+v", rep.Counts)
	}
}

// ===== 4. Full End-to-End Kotlin + smie.toml + CAS Cache Integration Test =====

func TestSmieWorkspaceKotlinEndToEndAndCASCaching(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml": `[workspace]
name = "analyzer-e2e"
kotlin = "2.5.20-Beta1"
`,
		"src/main/kotlin/demo/Main.kt": `package demo

import java.io.File
import java.io.FileInputStream
import java.math.BigDecimal

data class BadArrayDto(val id: Int, val payload: ByteArray)

data class GoodArrayDto(val id: Int, val payload: ByteArray) {
    override fun equals(other: Any?): Boolean =
        this === other || (other is GoodArrayDto && id == other.id && payload.contentEquals(other.payload))
    override fun hashCode(): Int = 31 * id + payload.contentHashCode()
}

data class DeliberateIgnoreArrayDto(val name: String, val payload: ByteArray) {
    override fun equals(other: Any?): Boolean = other is DeliberateIgnoreArrayDto && name == other.name
    override fun hashCode(): Int = name.hashCode()
}

class SampleRepo {
    fun fetch(id: Int): String = "row-$id"
}

fun main() {
    val a = BadArrayDto(1, byteArrayOf(1, 2))
    val b = GoodArrayDto(1, byteArrayOf(1, 2))
    val c = DeliberateIgnoreArrayDto("x", byteArrayOf(1))
    val dupSet = setOf("one", "two", "one")
    val dupMap = mapOf("k1" to 1, "k2" to 2, "k1" to 3)
    val repo = SampleRepo()
    val unusedLookup = repo.fetch(42)
    val _ = repo.fetch(99) // Kotlin unnamed variable MUST NOT be flagged!
    val bd = BigDecimal(0.5)
    println("$a $b $c $dupSet $dupMap $bd")
}

fun closedWithKotlinUse(f: File): ByteArray =
    FileInputStream(f).use { it.readAllBytes() }
`,
	})

	rep1, err := analyzer.Run(analyzer.Options{Dir: dir, Jobs: 2})
	if err != nil {
		t.Fatalf("first smie workspace analyze failed: %v", err)
	}
	if rep1.Mode != "smie" {
		t.Fatalf("expected mode=smie, got %q", rep1.Mode)
	}
	if rep1.Cached {
		t.Fatalf("expected first run Cached=false")
	}

	// Rule 4: array-in-data-class
	arrHits := findByRule(rep1.Findings, "array-in-data-class")
	if !hasSymbol(arrHits, "BadArrayDto") {
		t.Errorf("expected array-in-data-class for BadArrayDto, got %+v", arrHits)
	}
	if hasSymbol(arrHits, "GoodArrayDto") || hasSymbol(arrHits, "DeliberateIgnoreArrayDto") {
		t.Errorf("false positive array-in-data-class: %+v", arrHits)
	}

	// Rule 13: Kotlin setOf / mapOf duplicates
	dupHits := findByRule(rep1.Findings, "duplicate-collection-arg")
	if !hasSymbol(dupHits, `"one"`) || !hasSymbol(dupHits, `"k1"`) {
		t.Errorf("expected duplicate-collection-arg for Kotlin setOf/mapOf, got %+v", dupHits)
	}

	// Rule 12: Kotlin unused-call-variable vs `val _`
	uvHits := findByRule(rep1.Findings, "unused-call-variable")
	if !hasSymbol(uvHits, "unusedLookup") {
		t.Errorf("expected unused-call-variable for unusedLookup, got %+v", uvHits)
	}
	if len(uvHits) != 1 {
		t.Errorf("expected exactly 1 unused-call-variable (val _ must be silent), got %+v", uvHits)
	}

	// Rule 11: Kotlin .use {} (CloseableKt.closeFinally) must stay silent
	if resHits := findByRule(rep1.Findings, "unclosed-resource"); len(resHits) != 0 {
		t.Errorf("false positive unclosed-resource on Kotlin .use {}: %+v", resHits)
	}

	// Rule 5: BigDecimal(Double)
	if bdHits := findByRule(rep1.Findings, "bigdecimal-double-constructor"); len(bdHits) != 1 {
		t.Errorf("expected 1 bigdecimal-double-constructor, got %+v", bdHits)
	}

	// Second run MUST be a CAS cache hit!
	rep2, err := analyzer.Run(analyzer.Options{Dir: dir, Jobs: 2})
	if err != nil {
		t.Fatalf("second smie workspace analyze failed: %v", err)
	}
	if !rep2.Cached {
		t.Errorf("expected second run Cached=true")
	}
	if rep2.Counts.Total != rep1.Counts.Total {
		t.Errorf("cached report mismatch: %+v vs %+v", rep2.Counts, rep1.Counts)
	}
}

func TestKotlinDefaultBridgeAndLambdaSecuritySelfInvocation(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml": `[workspace]
name = "kotlin-sec-e2e"
kotlin = "2.5.20-Beta1"
`,
		"src/main/kotlin/org/springframework/stereotype/Service.kt": `package org.springframework.stereotype
@Target(AnnotationTarget.CLASS) @Retention(AnnotationRetention.RUNTIME) annotation class Service`,
		"src/main/kotlin/org/springframework/security/access/prepost/PreAuthorize.kt": `package org.springframework.security.access.prepost
@Target(AnnotationTarget.FUNCTION, AnnotationTarget.CLASS) @Retention(AnnotationRetention.RUNTIME) annotation class PreAuthorize(val value: String)`,
		"src/main/kotlin/no/reai/sec/Annotations.kt": `package no.reai.sec
import org.springframework.security.access.prepost.PreAuthorize
@Target(AnnotationTarget.FUNCTION, AnnotationTarget.CLASS) @Retention(AnnotationRetention.RUNTIME)
@PreAuthorize("hasAuthority('tenant:ledger:write')")
annotation class RequireLedgerWritePermission`,
		"src/main/kotlin/demo/OrderSvc.kt": `package demo
import no.reai.sec.RequireLedgerWritePermission
import org.springframework.stereotype.Service

class UsedRepo { fun load(): Int = 1 }
class UnusedRepo { fun load(): Int = 2 }

@Service
class OrderSvc(
    private val usedRepo: UsedRepo,
    private val unusedRepo: UnusedRepo,
) {
    fun publicTrigger() {
        // Calls protected method via Kotlin $default bridge (default argument!)
        listOf(1).forEach { protectedWithDefault() }
    }

    @RequireLedgerWritePermission
    fun protectedWithDefault(flag: Boolean = true): Int =
        if (flag) usedRepo.load() else 0
}
`,
	})

	rep, err := analyzer.Run(analyzer.Options{
		Dir:   dir,
		Jobs:  2,
		Rules: []string{"security-self-invocation", "unused-injected-dependency"},
	})
	if err != nil {
		t.Fatalf("analyze failed: %v", err)
	}
	secHits := findByRule(rep.Findings, "security-self-invocation")
	if !hasSymbol(secHits, "OrderSvc.publicTrigger->protectedWithDefault") {
		t.Errorf("expected security-self-invocation through Kotlin lambda + $default bridge, got: %+v", secHits)
	}
	depHits := findByRule(rep.Findings, "unused-injected-dependency")
	if !hasSymbol(depHits, "OrderSvc.unusedRepo") {
		t.Errorf("expected unused-injected-dependency for Kotlin private val unusedRepo, got: %+v", depHits)
	}
	if hasSymbol(depHits, "OrderSvc.usedRepo") {
		t.Errorf("false positive unused-injected-dependency for usedRepo: %+v", depHits)
	}
}
