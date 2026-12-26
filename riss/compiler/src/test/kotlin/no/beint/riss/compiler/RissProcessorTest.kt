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

    @Test
    fun `generic bindings handle nested shadowed parameters, nullability, collisions, value classes and type aliases`() {
        val errors = process(
            emptyMap(),
            """
            package no.example.a
            data class Item(val alpha: Int)
            """,
            """
            package no.example.b
            data class Item(val beta: String)
            """,
            """
            package no.example
            import no.beint.riss.RissDocument
            import org.springframework.web.bind.annotation.GetMapping
            import org.springframework.web.bind.annotation.RestController

            @RissDocument(title = "Generics", scanPackages = ["no.example"])
            class Docs

            typealias UserId = String
            typealias AliasPage<T> = Page<T>
            data class Page<T>(val items: List<T>)
            data class Batch<T>(val pages: Page<List<T>>)
            data class Box<U>(val value: U)
            data class Wrapper<T>(val box: Box<T?>)
            @JvmInline value class TypedId<T>(val raw: T)
            data class Holder(val id: TypedId<Long>, val userId: UserId)

            @RestController
            class GenericApi {
                @GetMapping("/batch") fun batch(): Batch<String> = Batch(Page(emptyList()))
                @GetMapping("/wrapper") fun wrapper(): Wrapper<String> = Wrapper(Box(null))
                @GetMapping("/box-nonnull") fun boxNonNull(): Box<String> = Box("x")
                @GetMapping("/box-nullable") fun boxNullable(): Box<String?> = Box(null)
                @GetMapping("/page-a") fun pageA(): Page<no.example.a.Item> = Page(emptyList())
                @GetMapping("/page-b") fun pageB(): AliasPage<no.example.b.Item> = Page(emptyList())
                @GetMapping("/holder") fun holder(): Holder = Holder(TypedId(1L), "u1")
            }
            """,
        )
        assertEquals("", errors)
        val json = generatedCatalog()
        assertContains(json, "\"Page_List_String\":{\"properties\":{\"items\":{\"items\":{\"items\":{\"type\":\"string\"},\"type\":\"array\"},\"type\":\"array\"}},\"required\":[\"items\"],\"type\":\"object\"}")
        assertContains(json, "\"Box_String\":{\"properties\":{\"value\":{\"type\":[\"string\",\"null\"]}},\"type\":\"object\"}")
        assertContains(json, "\"Box_String_2\":{\"properties\":{\"value\":{\"type\":\"string\"}},\"type\":\"object\"}")
        assertContains(json, "\"Page_Item\":{\"properties\":{\"items\":{\"items\":{\"${'$'}ref\":\"#/schemas/Item\"},\"type\":\"array\"}},\"required\":[\"items\"],\"type\":\"object\"}")
        assertContains(json, "\"Page_Item_2\":{\"properties\":{\"items\":{\"items\":{\"${'$'}ref\":\"#/schemas/Item_2\"},\"type\":\"array\"}},\"required\":[\"items\"],\"type\":\"object\"}")
        assertContains(json, "\"Holder\":{\"properties\":{\"id\":{\"format\":\"int64\",\"type\":\"integer\"},\"userId\":{\"type\":\"string\"}},\"required\":[\"id\",\"userId\"],\"type\":\"object\"}")
    }

    @Test
    fun `invalid decimal bounds keep diagnostics and tighter numeric bounds win`() {
        val errors = process(
            emptyMap(),
            """
            package no.example
            import no.beint.riss.RissDocument
            import no.beint.riss.doc.Schema
            import no.beint.riss.validation.DecimalMin
            import no.beint.riss.validation.Valid
            import org.springframework.web.bind.annotation.PostMapping
            import org.springframework.web.bind.annotation.RequestBody
            import org.springframework.web.bind.annotation.RestController
            import java.math.BigDecimal

            @RissDocument(title = "Bounds", scanPackages = ["no.example"])
            class Docs

            data class BadReq(
                @field:DecimalMin("not-a-number") val amount: BigDecimal,
                @field:Schema(minimum = "bad") val count: Int,
            )

            @RestController
            class BoundApi {
                @PostMapping("/bad") fun bad(@Valid @RequestBody req: BadReq): String = "ok"
            }
            """,
        )
        assertContains(errors, "RISS-VALIDATION no.example.BadReq.amount: @DecimalMin value 'not-a-number' is not a valid decimal number")
        assertContains(errors, "RISS-SCHEMA no.example.BadReq.count: @Schema minimum 'bad' is not a valid decimal number")

        val okErrors = process(
            emptyMap(),
            """
            package no.example
            import no.beint.riss.RissDocument
            import no.beint.riss.validation.Max
            import no.beint.riss.validation.Min
            import no.beint.riss.validation.Negative
            import no.beint.riss.validation.Positive
            import no.beint.riss.validation.Valid
            import org.springframework.web.bind.annotation.PostMapping
            import org.springframework.web.bind.annotation.RequestBody
            import org.springframework.web.bind.annotation.RestController

            @RissDocument(title = "Bounds", scanPackages = ["no.example"])
            class Docs

            data class BoundReq(
                @field:Min(10) @field:Positive val high: Int,
                @field:Max(-10) @field:Negative val low: Int,
            )

            @RestController
            class BoundApi {
                @PostMapping("/ok") fun ok(@Valid @RequestBody req: BoundReq): String = "ok"
            }
            """,
        )
        assertEquals("", okErrors)
        val json = generatedCatalog()
        assertContains(json, "\"high\":{\"format\":\"int32\",\"minimum\":10,\"type\":\"integer\"}")
        assertContains(json, "\"low\":{\"format\":\"int32\",\"maximum\":-10,\"type\":\"integer\"}")
    }

    @Test
    fun `enum source reader handles numeric literals, escapes, mixed case, annotations, bodies and jsonValue targets`() {
        val errors = process(
            emptyMap(),
            JSON_VALUE,
            """
            package no.example
            import com.fasterxml.jackson.annotation.JsonValue
            import no.beint.riss.RissDocument
            import org.springframework.web.bind.annotation.GetMapping
            import org.springframework.web.bind.annotation.RestController

            @RissDocument(title = "Enums", scanPackages = ["no.example"])
            class Docs

            const val HINT = "enum class Currency { FAKE(\"fake\") }"

            enum class Rate(@get:JsonValue val factor: Double) { HALF(0.5), FULL(1.0) }
            enum class BigCode(@get:JsonValue val code: Long) { ONE(1L), THOUSAND(1_000L) }
            enum class Escaped(@get:JsonValue val wire: String) { QUOTE("\""), SLASH("\\") }
            enum class Currency(@get:JsonValue val code: String, val fmt: String = "{}") { Nok("NOK"), Eur("EUR") }
            enum class Status(@get:JsonValue val wire: String) {
                @Deprecated("Use ACTIVE instead")
                OLD("old"),
                ACTIVE("active"),
            }
            enum class Op(@get:JsonValue val wire: String) {
                ADD("add") { override fun inverse() = SUB },
                SUB("sub") { override fun inverse() = ADD };
                abstract fun inverse(): Op
            }
            enum class MethodVal(val code: Int) {
                ONE(1), TWO(2);
                @JsonValue fun getCode(): Int = code
            }
            enum class ParamVal(@param:JsonValue val code: Int) {
                ONE(1), TWO(2)
            }
            class FirstScope { enum class Scoped(@get:JsonValue val wire: String) { ALPHA("a") } }
            class SecondScope { enum class Scoped(@get:JsonValue val wire: String) { BETA("b") } }

            data class EnumRes(
                val rate: Rate,
                val code: BigCode,
                val escaped: Escaped,
                val currency: Currency,
                val status: Status,
                val op: Op,
                val methodVal: MethodVal,
                val paramVal: ParamVal,
                val second: SecondScope.Scoped,
            )

            @RestController
            class EnumApi {
                @GetMapping("/enums") fun enums(): EnumRes = error("")
            }
            """,
        )
        assertEquals("", errors)
        val json = generatedCatalog()
        assertContains(json, "\"rate\":{\"enum\":[0.5,1.0],\"type\":\"number\"}")
        assertContains(json, "\"code\":{\"enum\":[1,1000],\"type\":\"integer\"}")
        assertContains(json, "\"escaped\":{\"enum\":[\"\\\"\",\"\\\\\"],\"type\":\"string\"}")
        assertContains(json, "\"currency\":{\"enum\":[\"NOK\",\"EUR\"],\"type\":\"string\"}")
        assertContains(json, "\"status\":{\"enum\":[\"old\",\"active\"],\"type\":\"string\"}")
        assertContains(json, "\"op\":{\"enum\":[\"add\",\"sub\"],\"type\":\"string\"}")
        assertContains(json, "\"methodVal\":{\"enum\":[1,2],\"type\":\"integer\"}")
        assertContains(json, "\"paramVal\":{\"enum\":[1,2],\"type\":\"integer\"}")
        assertContains(json, "\"second\":{\"enum\":[\"b\"],\"type\":\"string\"}")
    }

    @Test
    fun `responses preserve multiple produces, omit 204 bodies and merge media types across handlers`() {
        val errors = process(
            emptyMap(),
            """
            package no.example
            import no.beint.riss.RissDocument
            import no.beint.riss.doc.ApiResponse
            import org.springframework.http.ResponseEntity
            import org.springframework.web.bind.annotation.DeleteMapping
            import org.springframework.web.bind.annotation.GetMapping
            import org.springframework.web.bind.annotation.PathVariable
            import org.springframework.web.bind.annotation.RestController

            @RissDocument(title = "Media", scanPackages = ["no.example"])
            class Docs

            @RestController
            class MediaApi {
                @GetMapping("/export", produces = ["text/csv", "text/plain"])
                fun export(): String = "a,b"

                @DeleteMapping("/items/{id}")
                @ApiResponse(responseCode = "204", description = "Deleted")
                fun delete(@PathVariable id: Long): ResponseEntity<String> = ResponseEntity.noContent().build()

                @GetMapping("/report", produces = ["application/json"])
                fun reportJson(): String = "{}"

                @GetMapping("/report", produces = ["text/csv"])
                fun reportCsv(): String = "a,b"
            }
            """,
        )
        assertEquals("", errors)
        val json = generatedCatalog()
        assertContains(json, "\"mediaApi_export\":{\"method\":\"GET\",\"path\":\"/export\",\"returns\":{\"200\":{\"content\":{\"text/csv\":{\"schema\":{\"type\":\"string\"}},\"text/plain\":{\"schema\":{\"type\":\"string\"}}},\"description\":\"OK\"}},\"title\":\"Export\",\"topics\":[\"Media\"]}")
        assertContains(json, "\"mediaApi_delete\":{\"inputs\":{\"path\":{\"id\":{\"required\":true,\"schema\":{\"format\":\"int64\",\"type\":\"integer\"}}}},\"method\":\"DELETE\",\"path\":\"/items/{id}\",\"returns\":{\"204\":{\"description\":\"Deleted\"}},\"title\":\"Delete\",\"topics\":[\"Media\"]}")
        assertContains(json, "\"mediaApi_reportJson\":{\"method\":\"GET\",\"path\":\"/report\",\"returns\":{\"200\":{\"content\":{\"application/json\":{\"schema\":{\"type\":\"string\"}},\"text/csv\":{\"schema\":{\"type\":\"string\"}}},\"description\":\"OK\"}},\"title\":\"Report json / Report csv\",\"topics\":[\"Media\"]}")
    }

    @Test
    fun `validation compiler handles type alias containers, generic arrays and Java boxed primitives`() {
        val errors = processWithJava(
            emptyMap(),
            ktSources = arrayOf(
                """
                package no.example
                import no.beint.riss.RissDocument
                import no.beint.riss.validation.NotBlank
                import no.beint.riss.validation.Positive
                import no.beint.riss.validation.Size
                import no.beint.riss.validation.Valid
                import org.springframework.web.bind.annotation.GetMapping
                import org.springframework.web.bind.annotation.PathVariable
                import org.springframework.web.bind.annotation.PostMapping
                import org.springframework.web.bind.annotation.RequestBody
                import org.springframework.web.bind.annotation.RequestParam
                import org.springframework.web.bind.annotation.RestController

                @RissDocument(title = "Validation", scanPackages = ["no.example"])
                class Docs

                typealias TagList = List<@Size(max = 5) String>
                typealias BoxList<T> = List<T>
                data class ItemDto(@field:NotBlank val label: String)
                data class Page<T>(val items: List<T>)
                data class Req(val tags: TagList, val items: BoxList<@Valid ItemDto>)

                @RestController
                class ValidationApi {
                    @PostMapping("/req")
                    fun submit(@Valid @RequestBody req: Req): String = "ok"

                    @GetMapping("/arrays/{id}")
                    fun arrays(
                        @PathVariable @Positive id: Int,
                        @RequestParam groups: Array<List<String>>,
                        @RequestParam pages: Array<Page<String>>,
                    ): String = "ok"
                }
                """,
            ),
            javaSources = mapOf(
                "JavaApi.java" to """
                package no.example;
                import no.beint.riss.validation.Positive;
                import org.springframework.web.bind.annotation.GetMapping;
                import org.springframework.web.bind.annotation.RequestParam;
                import org.springframework.web.bind.annotation.RestController;

                @RestController
                public class JavaApi {
                    @GetMapping("/java")
                    public String check(@RequestParam @Positive Integer page, @RequestParam int limit) {
                        return "ok";
                    }
                }
                """,
            ),
        )
        assertEquals("", errors)
        val generated = dir.resolve("out/kotlin").toFile().walk().first { it.extension == "kt" }.readText()
        assertContains(generated, "ValidationSupport.lengthOf(v0_e)")
        assertContains(generated, "root.validate(v1_e, v1_p, sink)")
        assertContains(generated, "Array<List<*>>::class.java")
        assertContains(generated, "Array<no.example.Page<*>>::class.java")
        assertContains(generated, "MethodValidatorEntry(no.example.JavaApi::class.java, \"check\", arrayOf<Class<*>>(Int::class.javaObjectType, Int::class.javaPrimitiveType!!)")
    }

    private fun generatedCatalog(): String =
        dir.resolve("out/resources").toFile().walk().single { it.extension == "json" }.readText()

    /** Returns the errors, one per line. */
    private fun process(options: Map<String, String>, vararg sources: String): String =
        processWithJava(options, sources, emptyMap())

    private fun processWithJava(
        options: Map<String, String>,
        ktSources: Array<out String>,
        javaSources: Map<String, String>,
    ): String {
        dir.resolve("out").toFile().deleteRecursively()
        dir.resolve("src").toFile().deleteRecursively()
        dir.resolve("javaSrc").toFile().deleteRecursively()
        val root = dir.resolve("src").createDirectories()
        val javaRoot = dir.resolve("javaSrc").createDirectories()
        ktSources.forEachIndexed { i, source -> root.resolve("Source$i.kt").writeText(source.trimIndent()) }
        javaSources.forEach { (name, source) -> javaRoot.resolve(name).writeText(source.trimIndent()) }
        fun out(name: String) = dir.resolve("out/$name").createDirectories().toFile()
        val classpath = System.getProperty("java.class.path").split(File.pathSeparator).map(::File)
        val classpathFile = dir.resolve("classpath.txt").apply { writeText(classpath.joinToString(File.pathSeparator)) }
        val config = KSPJvmConfig.Builder().apply {
            moduleName = "example"
            sourceRoots = listOf(root.toFile())
            javaSourceRoots = listOf(javaRoot.toFile())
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

private const val JSON_VALUE = """
package com.fasterxml.jackson.annotation

@Target(AnnotationTarget.FUNCTION, AnnotationTarget.PROPERTY_GETTER, AnnotationTarget.FIELD, AnnotationTarget.VALUE_PARAMETER)
annotation class JsonValue(val value: Boolean = true)
"""

private const val PRE_AUTHORIZE = """
package org.springframework.security.access.prepost

@Target(AnnotationTarget.FUNCTION, AnnotationTarget.CLASS, AnnotationTarget.ANNOTATION_CLASS)
@Retention(AnnotationRetention.RUNTIME)
annotation class PreAuthorize(val value: String)
"""
