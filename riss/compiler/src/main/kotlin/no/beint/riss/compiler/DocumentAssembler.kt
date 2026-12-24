package no.beint.riss.compiler

import com.google.devtools.ksp.symbol.ClassKind
import com.google.devtools.ksp.symbol.KSAnnotated
import com.google.devtools.ksp.symbol.KSAnnotation
import com.google.devtools.ksp.symbol.KSClassDeclaration
import com.google.devtools.ksp.symbol.KSFile
import no.beint.riss.model.Contact
import no.beint.riss.model.Info
import no.beint.riss.model.MediaType
import no.beint.riss.model.ApiDocument
import no.beint.riss.model.Parameter
import no.beint.riss.model.PathItem
import no.beint.riss.model.Response
import no.beint.riss.model.Schema
import no.beint.riss.model.SecurityRequirement
import no.beint.riss.model.SecurityScheme
import no.beint.riss.model.Server
import no.beint.riss.model.Tag

internal data class AssembledDocument(
    val document: ApiDocument,
    val files: List<KSFile>,
    val specName: String,
    val globals: SharedFields,
)

private val httpStatus = Regex("[1-5][0-9]{2}")

internal class DocumentAssembler(
    private val enumReader: EnumReader,
    private val schemas: SchemaFactory,
    private val diagnostics: Diagnostics,
    private val options: RissOptions,
) {
    fun assemble(operations: List<ScannedOperation>, documentTypes: List<KSAnnotated>): AssembledDocument {
        val documentType = documentTypes.filterIsInstance<KSClassDeclaration>()
        if (documentType.size > 1) {
            diagnostics.error(
                "RISS-DOCUMENT",
                "multiple @RissDocument types: ${documentType.joinToString { it.qualified() }}",
                documentType[1],
            )
        }
        val declared = documentType.singleOrNull()
        val documentAnnotation = declared?.annotation(Names.RISS_DOCUMENT)
        val specName = documentAnnotation?.string("name") ?: options.specName
        if (!SPEC_NAME.matches(specName)) {
            diagnostics.error(
                "RISS-DOCUMENT",
                "document name '$specName' must be a URL path segment [A-Za-z][A-Za-z0-9._-]*",
                declared,
            )
        }
        val info = info(documentAnnotation)
        val paths = linkedMapOf<String, PathItem>()
        val tags = linkedMapOf<String, Tag>()
        val headers = headers(declared)
        val scopeHeaders = mutableMapOf<String, String>()
        for ((name, declarations) in headers.groupBy { it.name.lowercase() }) {
            val scopes = declarations.map { it.scope }.distinct()
            if (scopes.size > 1) diagnostics.error("RISS-SCOPE", "conflicting scopes for header '$name'", declared)
            scopes.singleOrNull()?.let { scopeHeaders[name] = it }
        }
        val scopeName = Regex("[a-z][a-z0-9_-]*")
        for (scope in (scopeHeaders.values + operations.flatMap { it.scopes }).distinct()) {
            if (!scope.matches(scopeName) || scope == "global" || scope == "all") {
                diagnostics.error("RISS-SCOPE", "invalid scope '$scope': use a lowercase name other than global or all", declared)
            }
        }
        val declaredDefaults = defaultResponses(declared)
        val pathVariableCodes = declaredDefaults.filter { it.pathVariablesOnly }.map { it.code }.toSet()
        val defaultResponses = declaredDefaults.groupBy { it.code }.mapValues { (_, extras) ->
            mergeResponses(extras)
        }
        operations.sortedWith(compareBy({ it.path }, { it.method })).forEach { scanned ->
            applyGlobals(scanned, headers, defaultResponses.filterKeys { '{' in scanned.path || it !in pathVariableCodes })
            val existing = paths[scanned.path]
            paths[scanned.path] = existing?.with(scanned.method, scanned.operation)
                ?: PathItem(mapOf(scanned.method.lowercase() to scanned.operation))
            scanned.operation.tags().forEach { name ->
                if (tags[name]?.description() == null) {
                    tags[name] = Tag(name, tagDescription(declared, scanned.controller, name))
                }
            }
        }
        addNamedSchemas(declared)
        validateRefs(paths, declared)
        val builder = ApiDocument.builder(info)
        paths.forEach(builder::path)
        tags.values.forEach(builder::tag)
        schemas.components().forEach(builder::schema)
        val schemes = securitySchemes(declared)
        schemes.forEach(builder::securityScheme)
        for (requirement in securityRequirements(documentAnnotation)) {
            if (requirement.name() !in schemes) {
                diagnostics.error("RISS-AUTH", "unknown security scheme '${requirement.name()}'", declared)
            }
            builder.security(requirement)
        }
        servers(declared).forEach(builder::server)
        val files = (operations.mapNotNull { it.file } + listOfNotNull(declared?.containingFile)).distinct()
        val globals = SharedFields(
            headers.map { it.parameter },
            defaultResponses,
            headers.associate { it.name to it.requiredFor },
            scopeHeaders,
        )
        return AssembledDocument(builder.build(), files, specName, globals)
    }

    private fun info(annotation: KSAnnotation?): Info {
        val title = annotation?.string("title")
            ?: options.title
            ?: "API"
        val version = annotation?.string("version")
            ?: options.version
        val description = annotation?.string("description")
        val contact = Contact.of(
            annotation?.string("contactName"),
            annotation?.string("contactEmail"),
            annotation?.string("contactUrl"),
        )
        return Info(title, version, description, contact)
    }

    private fun applyGlobals(
        scanned: ScannedOperation,
        headers: List<GlobalHeader>,
        defaultResponses: Map<String, Response>,
    ) {
        var operation = scanned.operation
        headers.forEach { header ->
            if (header.appliesTo(scanned.controller) && operation.parameters().none { it.name().equals(header.name, ignoreCase = true) && it.locatedIn() == "header" }) {
                operation = operation.withParameters(operation.parameters() + header.parameter)
            }
        }
        val responses = LinkedHashMap(operation.responses())
        defaultResponses.forEach { (code, response) ->
            responses.putIfAbsent(code, response)
        }
        scanned.operation = operation.withResponses(responses)

        // Only check guidance retained after merging handlers, against the final response set.
        val outcomes = scanned.guidance["outcomes"] as? List<*> ?: return
        for (outcome in outcomes) {
            val code = (outcome as? Map<*, *>)?.get("condition") as? String ?: continue
            if (code.matches(httpStatus) && code !in responses &&
                code.first() + "XX" !in responses && "default" !in responses
            ) {
                diagnostics.error("RISS-GUIDANCE", scanned.function.qualified(), "outcome references undeclared HTTP status $code", scanned.function)
            }
        }
    }

    private fun servers(declared: KSClassDeclaration?): List<Server> =
        declared?.annotationsNamed(Names.RISS_SERVER).orEmpty().mapNotNull { annotation ->
            annotation.string("url")?.let { url -> Server(url, annotation.string("description")) }
        }

    private fun addNamedSchemas(declared: KSClassDeclaration?) {
        declared ?: return
        declared.annotationsNamed(Names.RISS_STRING_SCHEMA).forEach { annotation ->
            val name = annotation.string("name") ?: return@forEach
            val builder = Schema.builder()
                .type("string")
                .description(annotation.string("description"))
                .pattern(annotation.string("pattern"))
                .example(annotation.string("example"))
            annotation.int("minLength")?.takeIf { it >= 0 }?.let(builder::minLength)
            annotation.int("maxLength")?.takeIf { it >= 0 }?.let(builder::maxLength)
            val explicit = annotation.strings("enumValues")
            val enumType = annotation.type("enumFrom")
            val values = if (explicit.isNotEmpty()) {
                explicit
            } else if (enumType != null && enumType.declaration.qualifiedName?.asString() != "java.lang.Void" &&
                enumType.declaration.qualifiedName?.asString() != "kotlin.Unit"
            ) {
                val enumClass = enumType.declaration as? KSClassDeclaration
                if (enumClass == null || enumClass.classKind != ClassKind.ENUM_CLASS) {
                    diagnostics.error("RISS-ENUM", "enumFrom for $name is not an enum", enumType.declaration)
                    emptyList()
                } else {
                    enumReader.values(
                        enumClass,
                        annotation.string("enumProperty"),
                        annotation.string("enumWhereProperty"),
                        annotation.string("enumWhereValue"),
                        name,
                    )
                }
            } else {
                emptyList()
            }
            if (values.isNotEmpty()) {
                builder.enumValues(values)
            }
            schemas.named(name, builder.build())
        }
        declared.annotationsNamed(Names.RISS_OBJECT_SCHEMA).forEach { annotation ->
            val name = annotation.string("name") ?: return@forEach
            val builder = Schema.builder()
                .type("object")
                .description(annotation.string("description"))
            annotation.annotations("properties").forEach { property ->
                val propertyName = property.string("name") ?: return@forEach
                val ref = property.string("ref")
                val type = property.string("type") ?: "string"
                val description = property.string("description")
                val example = property.string("example")
                val built = if (ref != null) {
                    val target = Schema.ref(if (ref.startsWith("#/")) ref else "#/schemas/$ref")
                    if (type == "array") {
                        Schema.builder()
                            .type("array")
                            .items(target)
                            .description(description)
                            .example(example)
                            .build()
                    } else {
                        target.toBuilder()
                            .description(description)
                            .example(example)
                            .build()
                    }
                } else {
                    Schema.builder()
                        .type(type)
                        .format(property.string("format"))
                        .description(description)
                        .example(example)
                        .build()
                }
                val schema = if (property.bool("nullable") == true) built.nullable() else built
                builder.property(propertyName, schema)
            }
            schemas.named(name, builder.build())
        }
    }

    private fun securitySchemes(declared: KSClassDeclaration?): Map<String, SecurityScheme> {
        val schemes = linkedMapOf<String, SecurityScheme>()
        declared?.annotationsNamed(Names.RISS_SECURITY_SCHEME)?.forEach { annotation ->
            val name = annotation.string("name")
            if (name == null || name in schemes) {
                val message = if (name == null) "blank security scheme name" else "duplicate security scheme '$name'"
                diagnostics.error("RISS-AUTH", message, declared)
                return@forEach
            }
            val header = annotation.string("headerName")
            schemes[name] = if (header != null) {
                SecurityScheme("apiKey", annotation.string("description"), null, null, header, "header")
            } else {
                SecurityScheme(
                    annotation.string("type") ?: "http",
                    annotation.string("description"),
                    annotation.string("scheme") ?: "bearer",
                    annotation.string("bearerFormat"),
                    null,
                    null,
                )
            }
        }
        return schemes
    }

    private fun securityRequirements(annotation: KSAnnotation?): List<SecurityRequirement> =
        annotation?.strings("security").orEmpty().map(SecurityRequirement::of)

    private fun headers(declared: KSClassDeclaration?): List<GlobalHeader> =
        declared?.annotationsNamed(Names.RISS_GLOBAL_HEADER).orEmpty().map { annotation ->
            GlobalHeader(
                name = annotation.string("name") ?: "header",
                description = annotation.string("description"),
                type = annotation.string("type") ?: "string",
                format = annotation.string("format"),
                required = annotation.bool("required") == true,
                requiredFor = annotation.strings("requiredFor"),
                scope = annotation.string("scope"),
                skipTypes = annotation.types("skipTypes").mapNotNull { it.declaration.qualifiedName?.asString() }.toSet(),
                onlyTypes = annotation.types("onlyTypes").mapNotNull { it.declaration.qualifiedName?.asString() }.toSet(),
                skipPackages = annotation.strings("skipPackages").toSet(),
            )
        }

    private fun defaultResponses(declared: KSClassDeclaration?): List<DefaultResponse> =
        declared?.annotationsNamed(Names.RISS_DEFAULT_RESPONSE).orEmpty().map { annotation ->
            DefaultResponse(
                code = annotation.string("code") ?: "500",
                description = annotation.string("description") ?: "Error",
                contentType = annotation.string("contentType"),
                schemaRef = annotation.string("schemaRef"),
                pathVariablesOnly = annotation.bool("pathVariablesOnly") == true,
            )
        }

    private fun tagDescription(
        declared: KSClassDeclaration?,
        controller: KSClassDeclaration,
        name: String,
    ): String? =
        declared?.annotationsNamed(Names.RISS_TAG)?.firstOrNull { it.string("name") == name }?.string("description")
            ?: controller.annotationsNamed(Names.DOC_TAG)
                .firstOrNull { it.string("name") == name }
                ?.string("description")

    private fun validateRefs(paths: Map<String, PathItem>, declared: KSClassDeclaration?) {
        val known = schemas.components().keys
        fun walk(schema: Schema?, location: String) {
            schema ?: return
            schema.ref()?.removePrefix("#/schemas/")?.let { name ->
                if (name !in known) {
                    diagnostics.error("RISS-REF", location, "unknown schema $name", declared)
                }
            }
            schema.properties().forEach { (name, property) -> walk(property, "$location.$name") }
            schema.items()?.let { walk(it, "$location[]") }
            schema.additionalProperties()?.let { walk(it, "$location.*") }
            schema.oneOf().forEach { walk(it, location) }
            schema.anyOf().forEach { walk(it, location) }
        }
        schemas.components().forEach { (name, schema) -> walk(schema, name) }
        paths.forEach { (path, item) ->
            item.operations().forEach { (method, operation) ->
                val here = "${method.uppercase()} $path"
                operation.parameters().forEach { parameter ->
                    walk(parameter.schema(), "$here ${parameter.name()}")
                }
                operation.requestBody()?.content()?.forEach { (mediaType, media) ->
                    walk(media.schema(), "$here $mediaType")
                }
                operation.responses().forEach { (code, response) ->
                    response.content().forEach { (mediaType, media) ->
                        walk(media.schema(), "$here $code $mediaType")
                    }
                }
            }
        }
    }

    private data class GlobalHeader(
        val name: String,
        val description: String?,
        val type: String,
        val format: String?,
        val required: Boolean,
        val requiredFor: List<String>,
        val scope: String?,
        val skipTypes: Set<String>,
        val onlyTypes: Set<String>,
        val skipPackages: Set<String>,
    ) {
        fun appliesTo(controller: KSClassDeclaration): Boolean {
            val qualified = controller.qualified()
            if (onlyTypes.isNotEmpty() && qualified !in onlyTypes) return false
            if (qualified in skipTypes) return false
            val pkg = controller.packageNameString()
            return skipPackages.none { pkg == it || pkg.startsWith("$it.") }
        }

        val parameter = Parameter(
            name, "header", description, required,
            Schema.builder().type(type).format(format).build(), null, null, null,
        )
    }

    private data class DefaultResponse(
        val code: String,
        val description: String,
        val contentType: String?,
        val schemaRef: String?,
        val pathVariablesOnly: Boolean,
    ) {
        fun media(): Pair<String, MediaType>? {
            if (schemaRef.isNullOrBlank()) return null
            val mediaType = contentType ?: "application/problem+json"
            val ref = if (schemaRef.startsWith("#/")) schemaRef else "#/schemas/$schemaRef"
            return mediaType to MediaType(Schema.ref(ref))
        }
    }

    private fun mergeResponses(extras: List<DefaultResponse>): Response {
        val description = extras.first().description
        val content = linkedMapOf<String, MediaType>()
        extras.forEach { extra -> extra.media()?.let { content.putIfAbsent(it.first, it.second) } }
        return Response(description, content)
    }

    private companion object {
        val SPEC_NAME = Regex("[A-Za-z][A-Za-z0-9._-]*")
    }
}
