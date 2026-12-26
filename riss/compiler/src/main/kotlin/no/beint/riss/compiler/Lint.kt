package no.beint.riss.compiler

import no.beint.riss.model.ApiDocument
import no.beint.riss.model.Operation
import no.beint.riss.model.Parameter
import no.beint.riss.model.Schema
import java.math.BigDecimal
import java.nio.file.Files
import java.nio.file.Path

/**
 * Naming and shape rules for the assembled document. A violation fails the build unless its key is in the baseline;
 * a baseline key that no longer matches fails too, so the baseline can only shrink.
 */
internal data class LintOptions(
    val bannedNames: Map<String, String> = emptyMap(),
    val bannedNamePatterns: Map<Regex, String> = emptyMap(),
    val bannedSchemaSuffixes: List<String> = emptyList(),
    val enumPattern: Regex? = null,
    val formatBySuffix: Map<String, String> = emptyMap(),
    val pageSchemaPrefix: String? = null,
    val positiveIds: Boolean = false,
    val kebabPaths: Boolean = false,
    val requireSummary: Boolean = false,
    val requireAuthorization: Boolean = false,
    val authorizationAnnotations: List<String> = DEFAULT_AUTHORIZATION_ANNOTATIONS,
    val publicPaths: List<String> = emptyList(),
    val baseline: Path? = null,
    val report: Path? = null,
) {
    val enabled: Boolean
        get() = bannedNames.isNotEmpty() || bannedNamePatterns.isNotEmpty() || bannedSchemaSuffixes.isNotEmpty() || enumPattern != null ||
            formatBySuffix.isNotEmpty() || pageSchemaPrefix != null || positiveIds || kebabPaths || requireSummary || requireAuthorization

    companion object {
        val DEFAULT_AUTHORIZATION_ANNOTATIONS = listOf("org.springframework.security.access.prepost.PreAuthorize")
    }
}

internal data class LintViolation(val key: String, val message: String)

internal class Lint(private val options: LintOptions) {
    fun violations(
        document: ApiDocument,
        authorizedOperations: Set<String> = emptySet(),
    ): List<LintViolation> {
        val found = mutableListOf<LintViolation>()
        document.paths().toSortedMap().forEach { (path, item) ->
            if (options.kebabPaths) {
                kebabPath(path, found)
            }
            item.operations().toSortedMap().forEach { (method, operation) ->
                val location = "${method.uppercase()} $path"
                if (options.requireSummary && operation.summary().isNullOrBlank()) {
                    found += LintViolation("SUMMARY $location", "operation must declare a non-blank summary")
                }
                if (options.requireAuthorization &&
                    location !in authorizedOperations &&
                    options.publicPaths.none { PathPatterns.matches(it, path) }
                ) {
                    found += LintViolation(
                        "AUTH $location",
                        "operation must declare an authorization annotation (e.g. @PreAuthorize) or be listed in lintPublicPaths",
                    )
                }
                val pathParams = operation.parameters().filter { it.locatedIn() == "path" }
                pathParams.forEach { parameter ->
                    value("$location {${parameter.name()}}", parameter.name(), parameter.schema(), found)
                    if (options.positiveIds) {
                        positiveId("$location {${parameter.name()}}", parameter, found)
                    }
                }
                val query = operation.parameters().filter { it.locatedIn() == "query" }
                query.forEach { parameter ->
                    value("$location ?${parameter.name()}", parameter.name(), parameter.schema(), found)
                    if (options.positiveIds) {
                        positiveId("$location ?${parameter.name()}", parameter, found)
                    }
                }
                page(location, operation, query, found)
            }
        }
        document.components().schemas().toSortedMap().forEach { (name, schema) ->
            options.bannedSchemaSuffixes.firstOrNull { name.substringBefore('_').endsWith(it) }?.let {
                found += LintViolation("SCHEMA $name", "schema names must not end in $it")
            }
            enum(name, schema, found)
            schema.properties().toSortedMap().forEach { (property, propertySchema) ->
                value("$name.$property", property, propertySchema, found)
            }
        }
        return found
    }

    /** Reports violations outside the baseline and baseline entries that no longer apply. */
    fun check(
        document: ApiDocument,
        diagnostics: Diagnostics,
        authorizedOperations: Set<String> = emptySet(),
    ) {
        val violations = violations(document, authorizedOperations)
        val baseline = options.baseline?.takeIf(Files::isRegularFile)?.let(::readBaseline).orEmpty()
        val fresh = violations.filter { it.key !in baseline }
        val stale = baseline - violations.map { it.key }.toSet()
        options.report?.let { report ->
            report.parent?.let(Files::createDirectories)
            Files.write(report, fresh.map { it.key })
        }
        fresh.take(MAX_REPORTED).forEach { diagnostics.error("RISS-LINT", it.key, it.message) }
        if (fresh.size > MAX_REPORTED) {
            diagnostics.error("RISS-LINT", "${fresh.size - MAX_REPORTED} more violations" + options.report?.let { "; all keys are in $it" }.orEmpty())
        }
        stale.sorted().take(MAX_REPORTED).forEach {
            diagnostics.error("RISS-LINT", it, "no longer violates a rule; remove it from the lint baseline")
        }
    }

    private fun kebabPath(path: String, found: MutableList<LintViolation>) {
        val segments = path.split('/').filter(String::isNotEmpty)
        for (segment in segments) {
            if (segment.startsWith('{') && segment.endsWith('}')) {
                val variable = segment.substring(1, segment.length - 1)
                if (!CAMEL_VAR.matches(variable)) {
                    found += LintViolation("PATH $path", "path variable '$segment' must be camelCase")
                    return
                }
            } else if (!KEBAB_SEGMENT.matches(segment)) {
                found += LintViolation("PATH $path", "path segment '$segment' must be lowercase kebab-case")
                return
            }
        }
    }

    private fun positiveId(key: String, parameter: Parameter, found: MutableList<LintViolation>) {
        val name = parameter.name()
        if (name != "id" && !name.endsWithWord("Id")) return
        val schema = parameter.schema()
        if ("integer" !in schema.types()) return
        if (!isPositiveInteger(schema)) {
            found += LintViolation("ID $key", "integer ID parameter '$name' must have @Positive or @Min(1)")
        }
    }

    private fun isPositiveInteger(schema: Schema): Boolean {
        val min = schema.minimum()
        val exMin = schema.exclusiveMinimum()
        return (min != null && min >= BigDecimal.ONE) || (exMin != null && exMin >= BigDecimal.ZERO)
    }

    private fun value(key: String, name: String, schema: Schema, found: MutableList<LintViolation>) {
        options.bannedNames[name]?.let { preferred ->
            found += LintViolation("NAME $key", "use '$preferred' instead of '$name'")
        }
        options.bannedNamePatterns.entries.firstOrNull { (pattern, _) -> pattern.matches(name) }?.let { (_, advice) ->
            found += LintViolation("NAME $key", advice)
        }
        enum(key, schema, found)
        if (schema.ref() == null) {
            options.formatBySuffix.entries.firstOrNull { (suffix, _) -> name.endsWithWord(suffix) }?.let { (suffix, format) ->
                if (schema.format() != format) {
                    found += LintViolation("FORMAT $key", "a name ending in '$suffix' must have format $format, or be renamed")
                }
            }
        }
    }

    private fun enum(key: String, schema: Schema, found: MutableList<LintViolation>) {
        val pattern = options.enumPattern ?: return
        val values = schema.enumValues().ifEmpty { schema.items()?.enumValues().orEmpty() }
        val invalid = values.filterNot(pattern::matches)
        if (invalid.isNotEmpty()) {
            found += LintViolation(
                "ENUM $key",
                "enum values must match ${pattern.pattern}: ${invalid.take(4).joinToString()}${if (invalid.size > 4) ", …" else ""}",
            )
        }
    }

    private fun page(location: String, operation: Operation, query: List<Parameter>, found: MutableList<LintViolation>) {
        val prefix = options.pageSchemaPrefix ?: return
        val byName = query.associateBy { it.name() }
        val pageParam = byName["page"]
        val pageSizeParam = byName["pageSize"]
        if (pageParam != null) {
            val response = operation.responses()["200"]?.content()?.values?.firstOrNull()?.schema()?.ref()?.substringAfterLast('/')
            if (pageSizeParam == null || response?.startsWith(prefix) != true) {
                found += LintViolation("PAGE $location", "an operation taking 'page' must also take 'pageSize' and return $prefix")
            }
            if ("integer" in pageParam.schema().types() && !isPositiveInteger(pageParam.schema())) {
                found += LintViolation("PAGE $location ?page", "'page' parameter must have @Positive or @Min(1)")
            }
        }
        if (pageSizeParam != null && "integer" in pageSizeParam.schema().types()) {
            val schema = pageSizeParam.schema()
            if (!isPositiveInteger(schema) || schema.maximum() == null) {
                found += LintViolation("PAGE $location ?pageSize", "'pageSize' parameter must have @Min(1)/@Positive and @Max(...)")
            }
        }
    }

    /** `createdAt` ends with the word `At`; `format` and `flat` do not. */
    private fun String.endsWithWord(suffix: String): Boolean =
        this == suffix.replaceFirstChar(Char::lowercaseChar) ||
            (endsWith(suffix) && length > suffix.length && !this[length - suffix.length - 1].isUpperCase())

    private fun readBaseline(path: Path): Set<String> =
        Files.readAllLines(path).map { it.substringBefore(" #").trim() }.filter { it.isNotEmpty() && !it.startsWith("#") }.toSet()

    private companion object {
        const val MAX_REPORTED = 40
        val KEBAB_SEGMENT = Regex("[a-z0-9]+(-[a-z0-9]+)*(?:\\.[a-z0-9]+)?")
        val CAMEL_VAR = Regex("[a-z][a-zA-Z0-9]*")
    }
}
