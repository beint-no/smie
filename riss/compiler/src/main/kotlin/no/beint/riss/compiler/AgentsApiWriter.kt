package no.beint.riss.compiler

import com.google.devtools.ksp.symbol.KSFunctionDeclaration
import no.beint.riss.model.ApiDocument

internal fun agentGuidance(function: KSFunctionDeclaration, diagnostics: Diagnostics): Map<String, Any> {
    val annotation = function.annotation(Names.AGENT_OPERATION) ?: return emptyMap()
    return buildMap {
        for (field in listOf("keywords", "preconditions", "effects")) {
            annotation.strings(field).takeIf { it.isNotEmpty() }?.let { put(field, it) }
        }
        annotation.string("retry")?.let { put("retry", it) }
        val outcomes = annotation.annotations("outcomes").mapNotNull {
            val condition = it.string("condition")
            val action = it.string("action")
            if (condition == null || action == null) {
                diagnostics.error("RISS-GUIDANCE", function.qualified(), "outcome needs a non-blank condition and action", function)
                return@mapNotNull null
            }
            mapOf("condition" to condition, "action" to action)
        }
        if (outcomes.isNotEmpty()) put("outcomes", outcomes)
    }
}

/** Compile directly from controller operations and shared wire types, keyed by stable operation ID. */
internal object AgentsApiWriter : ContractFields() {
    fun write(document: ApiDocument, globals: SharedFields, operations: List<ScannedOperation>): ByteArray {
        val scoped = globals.scopeHeaders.isNotEmpty() || operations.any { it.scopes.isNotEmpty() }
        val catalog = obj(
            "agentsapi" to 1,
            "title" to document.info().title(),
            "version" to document.info().version(),
            "description" to document.info().description(),
            "servers" to document.servers().map(::server).ifEmpty { null },
            "auth" to document.security().map(::security).ifEmpty { null },
            "schemes" to document.components().securitySchemes().mapValues { securityScheme(it.value) }.ifEmpty { null },
            "headers" to globals.headers.mapValues { (name, header) ->
                val contexts = globals.requiredFor[name].orEmpty()
                val fields = parameter(header) - "name" - "in" + obj("scope" to globals.scopeHeaders[name.lowercase()])
                if (header.required() || contexts.isEmpty()) fields
                else fields - "required" + ("requiredFor" to contexts)
            },
            "responses" to globals.responses.mapValues { response(it.value) },
            "topics" to document.tags().associate { it.name() to it.description().orEmpty() },
            "operations" to operations.associate { it.operation.operationId() to card(it, globals, scoped) },
            "schemas" to document.components().schemas().mapValues { schema(it.value) },
        )
        return CompactJsonWriter.write(catalog).encodeToByteArray()
    }

    private fun card(scanned: ScannedOperation, globals: SharedFields, scoped: Boolean): Map<String, Any> {
        val operation = scanned.operation
        val (headers, parameters) = operation.parameters().partition(globals::isShared)
        val scopes = if (scoped) {
            val selected = operation.parameters().filter { it.locatedIn() == "header" }
                .mapNotNull { globals.scopeHeaders[it.name().lowercase()] }
            (selected + scanned.scopes).distinct().sorted().ifEmpty { listOf("global") }
        } else null
        val shared = operation.responses().filter { (code, value) -> globals.responses[code] === value }.keys
        return obj(
            "method" to scanned.method.uppercase(),
            "path" to scanned.path,
            "title" to operation.summary(),
            "description" to operation.description()?.takeUnless { it == operation.summary() },
            "scopes" to scopes,
            "topics" to operation.tags().ifEmpty { null },
            "deprecated" to operation.deprecated().takeIf { it },
            "auth" to operation.security().map(::security).ifEmpty { null },
            "headers" to headers.map { it.name() }.ifEmpty { null },
            "inputs" to parameters.groupBy { it.locatedIn() }.mapValues { (_, group) ->
                group.associate { it.name() to parameter(it) - "in" - "name" }
            }.ifEmpty { null },
            "body" to operation.requestBody()?.let(::requestBody),
            "returns" to (operation.responses() - shared).mapValues { response(it.value) }.ifEmpty { null },
            "sharedResponses" to shared.sorted().ifEmpty { null },
        ) + scanned.guidance
    }
}
