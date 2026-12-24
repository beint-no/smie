package no.beint.riss.compiler

import com.google.devtools.ksp.impl.KotlinSymbolProcessing
import com.google.devtools.ksp.processing.KSPJvmConfig
import com.google.devtools.ksp.processing.KSPLogger
import com.google.devtools.ksp.symbol.KSNode
import org.junit.jupiter.api.io.TempDir
import java.io.File
import java.nio.file.Path
import kotlin.io.path.createDirectories
import kotlin.io.path.readText
import kotlin.io.path.writeText
import kotlin.test.Test
import kotlin.test.assertContains
import kotlin.test.assertEquals

/** Runs the processor on real sources, the way a build does. */
class RissProcessorTest {
    @TempDir
    lateinit var dir: Path

    @Test
    fun `authorization lint accepts direct, meta and class annotations, public paths and a baseline`() {
        val baseline = dir.resolve("lint-baseline.txt")
        val sources = arrayOf(
            PRE_AUTHORIZE,
            """
            package no.example

            import no.beint.riss.RissDocument
            import org.springframework.security.access.prepost.PreAuthorize
            import org.springframework.web.bind.annotation.GetMapping
            import org.springframework.web.bind.annotation.PostMapping
            import org.springframework.web.bind.annotation.RequestMapping
            import org.springframework.web.bind.annotation.RestController

            @RissDocument(name = "api", title = "Auth Test", version = "1", scanPackages = ["no.example"])
            class Docs

            @PreAuthorize("hasAuthority('LEDGER_READ')")
            @Target(AnnotationTarget.FUNCTION, AnnotationTarget.CLASS)
            @Retention(AnnotationRetention.RUNTIME)
            annotation class RequireLedgerReadPermission

            @RestController
            @RequestMapping("/api/public")
            class PublicApi {
                @GetMapping("/info")
                fun info(): String = "ok"
            }

            @RestController
            class HealthApi {
                @GetMapping("/api/health")
                fun health(): String = "ok"
            }

            @RestController
            @RequestMapping("/api/admin")
            @PreAuthorize("hasRole('ADMIN')")
            class AdminApi {
                @GetMapping("/users")
                fun users(): List<String> = emptyList()
            }

            @RestController
            @RequestMapping("/api/ledger")
            class LedgerApi {
                @GetMapping("/direct")
                @PreAuthorize("isAuthenticated()")
                fun direct(): String = "ok"

                @GetMapping("/meta")
                @RequireLedgerReadPermission
                fun meta(): String = "ok"

                @PostMapping("/unprotected")
                fun unprotected(): String = "oops"
            }
            """,
        )
        val options = mapOf(
            "riss.lint.requireAuthorization" to "true",
            "riss.lint.authorizationAnnotations" to "org.springframework.security.access.prepost.PreAuthorize",
            "riss.lint.publicPaths" to "/api/health,/api/public/**",
            "riss.lint.baseline" to baseline.toString(),
        )
        val errors = process(options, *sources)
        assertContains(errors, "RISS-LINT AUTH POST /api/ledger/unprotected: operation must declare an authorization annotation")
        assertEquals(1, "RISS-LINT AUTH ".toRegex().findAll(errors).map { errors.substring(it.range.first).lineSequence().first() }.distinct().count(), errors)

        baseline.writeText("AUTH POST /api/ledger/unprotected # tracked\n")
        assertEquals("", process(options, *sources))
    }

    @Test
    fun `request bodies with structured types need Valid`() {
        val missing = """
    @PostMapping("/missing")
    fun missing(@RequestBody body: PlainDto): String = body.name
        """
        val source = """
            package no.example

            import no.beint.riss.RissDocument
            import no.beint.riss.validation.Valid
            import org.springframework.web.bind.annotation.PostMapping
            import org.springframework.web.bind.annotation.RequestBody
            import org.springframework.web.bind.annotation.RequestMapping
            import org.springframework.web.bind.annotation.RestController

            @RissDocument(name = "api", title = "Body Valid Test", version = "1", scanPackages = ["no.example"])
            class Docs

            data class PlainDto(val name: String)
            enum class Kind { A, B }

            @RestController
            @RequestMapping("/api/items")
            class ItemApi {
                @PostMapping("/valid")
                fun createValid(@Valid @RequestBody body: PlainDto): String = body.name

                @PostMapping("/valid-list")
                fun createValidList(@RequestBody items: List<@Valid PlainDto>): Int = items.size

                @PostMapping("/raw-string")
                fun rawString(@RequestBody body: String): String = body

                @PostMapping("/raw-bytes")
                fun rawBytes(@RequestBody body: ByteArray): Int = body.size

                @PostMapping("/raw-enum")
                fun rawEnum(@RequestBody body: Kind): String = body.name
            }
            """
        val options = mapOf("riss.lint.requireValidRequestBody" to "true")
        assertContains(
            process(options, source.trimIndent().trimEnd().removeSuffix("}") + missing + "}"),
            "@RequestBody parameter 'body' of structured type 'PlainDto' must be annotated with @Valid",
        )
        assertEquals("", process(options, source))
    }

    @Test
    fun `validation without a catalog also checks request bodies`() {
        val source = """
            package no.example

            import no.beint.riss.validation.Valid
            import org.springframework.web.bind.annotation.PostMapping
            import org.springframework.web.bind.annotation.RequestBody
            import org.springframework.web.bind.annotation.RestController

            data class AdminCmd(val label: String)

            @RestController
            class AdminApi {
                @PostMapping("/admin/raw")
                fun rawMap(@RequestBody payload: Map<String, Any>): Int = payload.size

                @PostMapping("/admin/missing-list")
                fun missingList(@RequestBody cmds: List<AdminCmd>): Int = cmds.size
            }
            """
        val options = mapOf("riss.catalog" to "false", "riss.lint.requireValidRequestBody" to "true")
        assertContains(
            process(options, source),
            "@RequestBody parameter 'cmds' of structured type 'List<AdminCmd>' must be annotated with @Valid",
        )
        assertEquals("", process(options, source.replace("List<AdminCmd>", "List<@Valid AdminCmd>")))
    }

    @Test
    fun `inputs that a catalog cannot describe are errors`() {
        val errors = process(
            emptyMap(),
            """
            package no.example
            import no.beint.riss.*
            import org.springframework.web.bind.annotation.*

            @RissDocument(title = "Example", scanPackages = ["no.example"], security = ["missing"])
            @RissDefaultResponse(code = "404", description = "Missing", pathVariablesOnly = true)
            @RissSecurityScheme(name = "token")
            @RissSecurityScheme(name = "token", headerName = "X-Token")
            class Docs

            @RestController
            class Broken {
                @GetMapping("/status")
                @AgentOperation(outcomes = [
                    AgentOperation.Outcome(condition = "200", action = " "),
                    AgentOperation.Outcome(condition = "404", action = "Check ID"),
                ])
                fun status(@RequestParam("q") first: Int, @RequestParam("q") second: String,
                           @RequestHeader("X-ID") id: Int, @RequestHeader("x-id") other: String) = "ok"

                @PutMapping("/status")
                fun status(@RequestBody value: String) = value

                @PostMapping("/a")
                @no.beint.riss.doc.Operation(operationId = "sharedOp")
                fun first() = "a"

                @PostMapping("/b")
                @no.beint.riss.doc.Operation(operationId = "sharedOp")
                fun second() = "b"
            }
            """,
        )
        assertContains(errors, "unknown security scheme 'missing'")
        assertContains(errors, "duplicate security scheme 'token'")
        assertContains(errors, "duplicate query input 'q'")
        assertContains(errors, "duplicate header input 'x-id'")
        assertContains(errors, "outcome references undeclared HTTP status 404")
        assertContains(errors, "outcome needs a non-blank condition and action")
        assertContains(errors, "RISS-OPID")
        assertContains(errors, "duplicate operationId 'broken_status'")
        assertContains(errors, "duplicate operationId 'sharedOp'")
    }

    @Test
    fun `the catalog is the only document`() {
        val errors = process(
            emptyMap(),
            """
            package no.example
            import no.beint.riss.*
            import no.beint.riss.doc.Operation
            import org.springframework.web.bind.annotation.GetMapping
            import org.springframework.web.bind.annotation.RestController

            @RissDocument(title = "Example", scanPackages = ["no.example"])
            @RissDefaultResponse(code = "401", description = "Unauthorized")
            @RissDefaultResponse(code = "5XX", description = "Server error")
            class Docs

            @RestController
            class StatusApi {
                @Operation(summary = "Check availability")
                @AgentOperation(outcomes = [
                    AgentOperation.Outcome(condition = "401", action = "Check credentials"),
                    AgentOperation.Outcome(condition = "503", action = "Retry later"),
                    AgentOperation.Outcome(condition = "No data", action = "Wait"),
                ])
                @GetMapping("/status")
                fun status(): String = "ok"

                @org.springframework.web.bind.annotation.PostMapping("/upload", consumes = ["application/json"])
                fun upload(@org.springframework.web.bind.annotation.RequestBody body: String): String = body

                @org.springframework.web.bind.annotation.PostMapping("/upload", consumes = ["text/plain"])
                fun upload(@org.springframework.web.bind.annotation.RequestParam("count") count: Int): String = count.toString()
            }
            """,
        )
        assertEquals("", errors)
        val documents = dir.resolve("out/resources").toFile().walk().filter { it.extension == "json" }.toList()
        assertEquals(listOf("RissSpec.agents.json"), documents.map { it.name })
        assertContains(documents.single().readText(), "Check availability")
    }

    /** Returns the errors, one per line. */
    private fun process(options: Map<String, String>, vararg sources: String): String {
        dir.resolve("out").toFile().deleteRecursively()
        val root = dir.resolve("src").createDirectories()
        sources.forEachIndexed { i, source -> root.resolve("Source$i.kt").writeText(source.trimIndent()) }
        fun out(name: String) = dir.resolve("out/$name").createDirectories().toFile()
        val classpath = System.getProperty("java.class.path").split(File.pathSeparator).map(::File)
        val classpathFile = dir.resolve("classpath.txt").apply { writeText(classpath.joinToString(File.pathSeparator)) }
        val config = KSPJvmConfig.Builder().apply {
            moduleName = "example"
            sourceRoots = listOf(root.toFile())
            libraries = classpath
            jdkHome = File(System.getProperty("java.home"))
            jvmTarget = "27"
            languageVersion = "2.5"
            apiVersion = "2.5"
            projectBaseDir = dir.toFile()
            outputBaseDir = out("")
            cachesDir = out("caches")
            classOutputDir = out("classes")
            kotlinOutputDir = out("kotlin")
            javaOutputDir = out("java")
            resourceOutputDir = out("resources")
            processorOptions = mapOf(
                "riss.package" to "no.example.riss.generated",
                "riss.registry" to "RissSpec",
                "riss.validatorRegistry" to "RissValidators",
                "riss.catalog" to "true",
                "riss.validation" to "true",
                "riss.specName" to "api",
                "riss.version" to "1",
                "riss.strict" to "true",
                "riss.classpathFile" to classpathFile.toString(),
            ) + options
        }.build()
        val errors = mutableListOf<String>()
        val logger = object : KSPLogger {
            override fun logging(message: String, symbol: KSNode?) = Unit
            override fun info(message: String, symbol: KSNode?) = Unit
            override fun warn(message: String, symbol: KSNode?) = Unit
            override fun error(message: String, symbol: KSNode?) { errors += message }
            override fun exception(e: Throwable) { errors += e.stackTraceToString() }
        }
        val exit = KotlinSymbolProcessing(config, listOf(RissProcessorProvider()), logger).execute()
        assertEquals(errors.isEmpty(), exit == KotlinSymbolProcessing.ExitCode.OK, errors.joinToString("\n"))
        return errors.joinToString("\n")
    }
}

private const val PRE_AUTHORIZE = """
package org.springframework.security.access.prepost

@Target(AnnotationTarget.FUNCTION, AnnotationTarget.CLASS, AnnotationTarget.ANNOTATION_CLASS)
@Retention(AnnotationRetention.RUNTIME)
annotation class PreAuthorize(val value: String)
"""
