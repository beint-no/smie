package no.beint.riss.compiler

import com.google.devtools.ksp.getDeclaredProperties
import com.google.devtools.ksp.symbol.KSAnnotated
import com.google.devtools.ksp.symbol.KSAnnotation
import com.google.devtools.ksp.symbol.KSClassDeclaration
import com.google.devtools.ksp.symbol.KSFile
import com.google.devtools.ksp.symbol.KSFunctionDeclaration
import com.google.devtools.ksp.symbol.KSPropertyDeclaration
import com.google.devtools.ksp.symbol.KSType
import com.google.devtools.ksp.symbol.KSValueParameter
import com.google.devtools.ksp.symbol.Nullability
import no.beint.riss.model.MediaType
import no.beint.riss.model.Operation
import no.beint.riss.model.Parameter
import no.beint.riss.model.RequestBody
import no.beint.riss.model.Response
import no.beint.riss.model.Schema

internal data class ScannedOperation(
    val method: String,
    val path: String,
    var operation: Operation,
    val controller: KSClassDeclaration,
    val function: KSFunctionDeclaration,
    val file: KSFile?,
    val authorized: Boolean = false,
    val scopes: List<String> = function.annotation(Names.AGENT_OPERATION)?.strings("scopes").orEmpty(),
    val guidance: Map<String, Any>,
)

internal class ControllerScanner(
    private val schemas: SchemaFactory,
    private val diagnostics: Diagnostics,
    private val scanPackages: List<String>,
    private val includePaths: List<String>,
    private val excludePaths: List<String>,
    private val authorizationAnnotations: Set<String> = emptySet(),
) {
    fun scan(functions: Sequence<KSFunctionDeclaration>): List<ScannedOperation> {
        val operations = mutableListOf<ScannedOperation>()
        val controllerAuthorizedCache = java.util.IdentityHashMap<KSClassDeclaration, Boolean>()
        functions.forEach { function ->
            val controller = function.parentDeclaration as? KSClassDeclaration ?: return@forEach
            if (!includedPackage(controller.packageNameString())) return@forEach
            if (ignored(controller) || ignored(function)) return@forEach
            val mapping = mapping(function) ?: return@forEach
            val authorized = if (authorizationAnnotations.isNotEmpty()) {
                controllerAuthorizedCache.getOrPut(controller) {
                    controller.hasAnyMetaAnnotation(authorizationAnnotations)
                } || function.hasAnyMetaAnnotation(authorizationAnnotations)
            } else {
                false
            }
            val prefixes = classPaths(controller)
            val paths = mapping.paths.ifEmpty { listOf("") }
            prefixes.forEach { prefix ->
                paths.forEach { path ->
                    val pattern = PathPatterns.combine(prefix, path)
                    if (!PathPatterns.included(pattern, includePaths, excludePaths)) return@forEach
                    mapping.methods.forEach { method ->
                        val operation = operation(controller, function, mapping, pattern)
                        operations += ScannedOperation(
                            method = method,
                            path = pattern,
                            operation = operation,
                            controller = controller,
                            function = function,
                            file = function.containingFile ?: controller.containingFile,
                            authorized = authorized,
                            guidance = agentGuidance(function, diagnostics),
                        )
                    }
                }
            }
        }
        return validateUniqueOperationIds(mergeDuplicates(operations))
    }

    private fun operation(
        controller: KSClassDeclaration,
        function: KSFunctionDeclaration,
        mapping: Mapping,
        path: String,
    ): Operation {
        val doc = function.annotation(Names.DOC_OPERATION)
        val location = "${controller.qualified()}.${function.simpleName.asString()}"
        val id = operationId(controller, function, doc?.string("operationId"))
        val builder = Operation.builder(id)
            .summary(doc?.string("summary") ?: humanize(function.simpleName.asString()))
            .description(doc?.string("description"))
            .deprecated(deprecated(function, doc))
        tags(controller, function).forEach(builder::tag)
        val pathVariables = pathVariableNames(path)
        val seenPath = mutableSetOf<String>()
        function.parameters.forEach { parameter ->
            when {
                ignoredParameter(parameter) || hiddenParameter(parameter) -> {}
                parameter.annotation(Names.PATH_VARIABLE) != null -> {
                    val parsed = pathParameter(parameter, pathVariables, location)
                    if (parsed != null) {
                        builder.parameter(parsed)
                        seenPath += parsed.name
                    }
                }
                parameterObject(parameter) -> flattenQuery(parameter, location).forEach(builder::parameter)
                parameter.annotation(Names.REQUEST_PARAM) != null -> {
                    if (!isFile(parameter.type.resolve())) {
                        builder.parameter(queryParameter(parameter, location))
                    }
                }
                parameter.annotation(Names.REQUEST_HEADER) != null ->
                    builder.parameter(headerParameter(parameter, location))
            }
        }
        pathVariables.filterNot(seenPath::contains).forEach { name ->
            diagnostics.error("RISS-PATH", location, "path variable {$name} has no @PathVariable", function)
        }
        requestBody(function, mapping, location)?.let(builder::requestBody)
        responses(controller, function, mapping, location).forEach { (code, response) -> builder.response(code, response) }
        val operation = builder.build()
        // Each wire name has one schema per input location on the card.
        val seen = mutableSetOf<Pair<String, String>>()
        for (input in operation.parameters()) {
            val kind = input.locatedIn()
            val name = if (kind == "header") input.name().lowercase() else input.name()
            if (!seen.add(kind to name)) {
                diagnostics.error("RISS-PARAM", location, "duplicate $kind input '$name'", function)
            }
        }
        return operation
    }

    private fun requestBody(
        function: KSFunctionDeclaration,
        mapping: Mapping,
        location: String,
    ): RequestBody? {
        val parts = function.parameters.filter { parameter ->
            parameter.annotation(Names.REQUEST_PART) != null ||
                (parameter.annotation(Names.REQUEST_PARAM) != null && isFile(parameter.type.resolve()))
        }
        if (parts.isNotEmpty()) {
            val objectSchema = Schema.builder().type("object")
            var anyRequired = false
            parts.forEach { parameter ->
                val name = parameterName(parameter, Names.REQUEST_PARAM)
                    ?: parameterName(parameter, Names.REQUEST_PART)
                    ?: parameter.name?.asString()
                    ?: "file"
                val type = parameter.type.resolve()
                val baseSchema = schemas.schema(type, "$location.$name", parameter)
                val description = baseSchema.description()?.takeUnless { it == "Any JSON value" }
                    ?: parameter.annotation(Names.DOC_PARAMETER)?.string("description")
                val schema = if (description != null) baseSchema.withDescription(description) else baseSchema
                objectSchema.property(name, schema)
                val binding = parameter.annotation(Names.REQUEST_PART) ?: parameter.annotation(Names.REQUEST_PARAM)
                if (required(parameter, type, binding)) {
                    objectSchema.require(name)
                    anyRequired = true
                }
            }
            val mediaTypes = mapping.consumes.ifEmpty { listOf("multipart/form-data") }
            val bodySchema = objectSchema.build()
            return RequestBody(
                null,
                anyRequired,
                mediaTypes.associateWith { MediaType(bodySchema) },
            )
        }
        val body = function.parameters.firstOrNull { it.annotation(Names.REQUEST_BODY) != null } ?: return null
        val type = body.type.resolve()
        val docBody = body.annotation(Names.DOC_REQUEST_BODY)
        val content = docBody?.annotations("content")?.firstOrNull()
        val implementation = content?.annotation("schema")?.type("implementation")
        val implementationName = implementation?.declaration?.qualifiedName?.asString()
        val schema = if (implementation != null && implementationName !in IGNORE_IMPLEMENTATIONS) {
            schemas.schema(implementation, location, body, usage = SchemaUsage.ROOT)
        } else {
            schemas.schema(type, location, body, usage = SchemaUsage.ROOT)
        }
        val mediaTypes = listOfNotNull(content?.string("mediaType"))
            .ifEmpty { mapping.consumes }
            .ifEmpty { listOf("application/json") }
        val example = content?.annotations("examples")?.firstOrNull()?.string("value")
        val required = docBody?.bool("required") ?: required(body, type, body.annotation(Names.REQUEST_BODY))
        return RequestBody(
            docBody?.string("description"),
            required,
            mediaTypes.associateWith { MediaType(schema, example) },
        )
    }

    private fun responses(
        controller: KSClassDeclaration,
        function: KSFunctionDeclaration,
        mapping: Mapping,
        location: String,
    ): Map<String, Response> {
        val declared = docResponses(controller, function)
        val result = linkedMapOf<String, Response>()
        declared.forEach { annotation ->
            val code = annotation.string("responseCode") ?: "200"
            val description = annotation.string("description") ?: defaultDescription(code)
            val contents = annotation.annotations("content")
            if (contents.isEmpty()) {
                result[code] = if (code.startsWith("2") && code != "204") {
                    successResponse(function, mapping, location, description)
                } else {
                    Response.of(description)
                }
            } else {
                val media = linkedMapOf<String, MediaType>()
                contents.forEach { content ->
                    val mediaTypes = listOfNotNull(content.string("mediaType"))
                        .ifEmpty { mapping.produces }
                        .ifEmpty { listOf("application/json") }
                    val schemaAnnotation = content.annotation("schema")
                    val implementation = schemaAnnotation?.type("implementation")
                    val implementationName = implementation?.declaration?.qualifiedName?.asString()
                    val schema = schemaAnnotation?.string("ref")?.let { Schema.ref(normalizeRef(it)) }
                        ?: implementation?.takeIf { implementationName !in IGNORE_IMPLEMENTATIONS }
                            ?.let { schemas.schema(it, location, usage = SchemaUsage.ROOT) }
                        ?: successSchema(function, location)
                    mediaTypes.forEach { mediaType -> media[mediaType] = MediaType(schema) }
                }
                result[code] = Response(description, media)
            }
        }
        if (result.keys.none { it.startsWith("2") }) {
            val (code, reason) = responseStatus(controller, function)
            val description = reason ?: defaultDescription(code)
            result.putIfAbsent(
                code,
                if (code == "204") Response.of(description) else successResponse(function, mapping, location, description),
            )
        }
        return result
    }

    private fun responseStatus(controller: KSClassDeclaration, function: KSFunctionDeclaration): Pair<String, String?> {
        val annotation = function.annotation(Names.RESPONSE_STATUS)
            ?: controller.annotation(Names.RESPONSE_STATUS)
            ?: return "200" to null
        val code = annotation.enumName("code")
        val value = annotation.enumName("value")
        val chosen = when {
            code != null && code != "INTERNAL_SERVER_ERROR" -> code
            value != null && value != "INTERNAL_SERVER_ERROR" -> value
            else -> code ?: value
        }
        return (HTTP_STATUS_CODES[chosen] ?: "200") to annotation.string("reason")
    }

    private fun successResponse(
        function: KSFunctionDeclaration,
        mapping: Mapping,
        location: String,
        description: String = "OK",
    ): Response {
        val raw = function.returnType?.resolve() ?: return Response.of(description)
        val type = schemas.unwrap(raw)
        val qualified = type.declaration.qualifiedName?.asString()
        if (qualified == null || qualified in VOID_TYPES) {
            return Response.of(description)
        }
        val mediaTypes = mapping.produces.ifEmpty { listOf("application/json") }
        val schema = schemas.schema(raw, location, usage = SchemaUsage.ROOT)
        return Response(description, mediaTypes.associateWith { MediaType(schema) })
    }

    private fun successSchema(function: KSFunctionDeclaration, location: String): Schema {
        val raw = function.returnType?.resolve() ?: return Schema.builder().type("object").build()
        val type = schemas.unwrap(raw)
        val qualified = type.declaration.qualifiedName?.asString()
        if (qualified == null || qualified in VOID_TYPES) {
            return Schema.builder().type("object").build()
        }
        return schemas.schema(raw, location, usage = SchemaUsage.ROOT)
    }

    private fun docResponses(controller: KSClassDeclaration, function: KSFunctionDeclaration): List<KSAnnotation> {
        val fromFunction = directResponses(function) +
            function.annotation(Names.DOC_OPERATION)?.annotations("responses").orEmpty()
        val fromController = directResponses(controller)
        return (fromFunction + fromController).distinctBy { it.string("responseCode") ?: "200" }
    }

    private fun directResponses(host: KSAnnotated): List<KSAnnotation> =
        host.annotationsNamed(Names.DOC_API_RESPONSE)

    private fun pathParameter(
        parameter: KSValueParameter,
        pathVariables: Set<String>,
        location: String,
    ): Parameter? {
        val name = parameterName(parameter, Names.PATH_VARIABLE) ?: parameter.name?.asString() ?: return null
        if (name !in pathVariables) {
            diagnostics.error("RISS-PATH", location, "@PathVariable $name is not in the path", parameter)
        }
        val type = parameter.type.resolve()
        val doc = parameter.annotation(Names.DOC_PARAMETER)
        return Parameter(
            name,
            "path",
            doc?.string("description"),
            true,
            schemas.schema(type, "$location.$name", parameter),
            style(doc),
            explode(doc),
            doc?.string("example"),
        )
    }

    private fun queryParameter(parameter: KSValueParameter, location: String): Parameter {
        val annotation = parameter.annotation(Names.REQUEST_PARAM)
        val name = parameterName(parameter, Names.REQUEST_PARAM)
            ?: parameter.name?.asString()
            ?: "param"
        val type = parameter.type.resolve()
        val doc = parameter.annotation(Names.DOC_PARAMETER)
        val default = defaultValue(annotation)
        return Parameter(
            name,
            "query",
            doc?.string("description"),
            default == null && required(parameter, type, annotation),
            schemas.schema(type, "$location.$name", parameter).withDefault(default),
            style(doc),
            explode(doc),
            doc?.string("example"),
        )
    }

    private fun headerParameter(parameter: KSValueParameter, location: String): Parameter {
        val name = parameterName(parameter, Names.REQUEST_HEADER)
            ?: parameter.name?.asString()
            ?: "header"
        val type = parameter.type.resolve()
        val doc = parameter.annotation(Names.DOC_PARAMETER)
        val annotation = parameter.annotation(Names.REQUEST_HEADER)
        val default = defaultValue(annotation)
        val required = default == null && required(parameter, type, annotation)
        return Parameter.header(name, schemas.schema(type, "$location.$name", parameter).withDefault(default), required)
            .withDescription(doc?.string("description") ?: "")
    }

    /** Spring never requires a nullable parameter or one with a Kotlin default, whatever the binding annotation says. */
    private fun required(parameter: KSValueParameter, type: KSType, binding: KSAnnotation?): Boolean =
        binding?.bool("required") != false && type.nullability != Nullability.NULLABLE && !parameter.hasDefault

    /** A binding with a default value, even an empty one, is optional whatever its required attribute says. */
    private fun defaultValue(binding: KSAnnotation?): String? =
        (binding?.argument("defaultValue") as? String)?.takeUnless { it == Names.SPRING_DEFAULT_NONE }

    private fun Schema.withDefault(default: String?): Schema =
        if (default.isNullOrEmpty() || defaultValue() != null) this else toBuilder().defaultValue(default).build()

    private fun flattenQuery(parameter: KSValueParameter, location: String): List<Parameter> {
        val type = parameter.type.resolve()
        val declaration = type.declaration as? KSClassDeclaration ?: run {
            diagnostics.error("RISS-PARAM", location, "@ParameterObject must be a class", parameter)
            return emptyList()
        }
        val constructor = declaration.primaryConstructor
        val properties = declaration.getDeclaredProperties().associateBy { it.simpleName.asString() }
        val source: List<Pair<KSAnnotated, KSType>> =
            if (constructor != null && constructor.parameters.isNotEmpty()) {
                constructor.parameters.mapNotNull { value ->
                    value.name ?: return@mapNotNull null
                    value to value.type.resolve()
                }
            } else {
                properties.values.map { property ->
                    property to property.type.resolve()
                }.toList()
            }
        return source.mapNotNull { (annotated, propertyType) ->
            val name = when (annotated) {
                is KSValueParameter ->
                    annotated.annotation(Names.JSON_PROPERTY)?.string("value")
                        ?: annotated.name?.asString()
                is KSPropertyDeclaration ->
                    annotated.annotation(Names.JSON_PROPERTY)?.string("value")
                        ?: annotated.simpleName.asString()
                else -> null
            } ?: return@mapNotNull null
            if (name == "Companion") return@mapNotNull null
            val sources = listOfNotNull(
                annotated,
                (annotated as? KSValueParameter)?.let { value ->
                    properties[value.name?.asString()]
                },
            )
            val doc = sources.firstNotNullOfOrNull { it.annotation(Names.DOC_SCHEMA) }
            val required = when (annotated) {
                is KSValueParameter ->
                    propertyType.nullability != Nullability.NULLABLE && !annotated.hasDefault
                else -> propertyType.nullability != Nullability.NULLABLE
            }
            Parameter(
                name,
                "query",
                doc?.string("description"),
                required,
                schemas.schema(propertyType, "$location.$name", *sources.toTypedArray()),
                null,
                null,
                doc?.string("example"),
            )
        }
    }

    private fun mapping(function: KSFunctionDeclaration): Mapping? {
        Names.mappings.forEach { (annotationName, methods) ->
            val annotation = function.annotation(annotationName) ?: return@forEach
            val resolvedMethods = methods.ifEmpty { requestMethods(annotation) }.ifEmpty { setOf("GET") }
            return Mapping(
                methods = resolvedMethods,
                paths = paths(annotation),
                consumes = annotation.strings("consumes"),
                produces = annotation.strings("produces"),
            )
        }
        return null
    }

    private fun classPaths(controller: KSClassDeclaration): List<String> {
        val mapping = controller.annotation(Names.REQUEST_MAPPING) ?: return listOf("")
        return paths(mapping).ifEmpty { listOf("") }
    }

    private fun paths(annotation: KSAnnotation): List<String> {
        val values = annotation.strings("value") + annotation.strings("path")
        return values.distinct().ifEmpty { listOf("") }
    }

    private fun requestMethods(annotation: KSAnnotation): Set<String> =
        annotation.arguments
            .firstOrNull { it.name?.asString() == "method" }
            ?.let { value ->
                when (val raw = value.value) {
                    is List<*> -> raw.mapNotNull(::enumName)
                    else -> listOfNotNull(enumName(raw))
                }
            }
            ?.toSet()
            .orEmpty()

    private fun tags(controller: KSClassDeclaration, function: KSFunctionDeclaration): List<String> {
        val fromFunction = function.annotationsNamed(Names.DOC_TAG).mapNotNull { it.string("name") }
        val fromClass = controller.annotationsNamed(Names.DOC_TAG).mapNotNull { it.string("name") }
        val names = (fromFunction + fromClass).distinct()
        return names.ifEmpty { listOf(humanize(controller.simpleName.asString().removeSuffix("Api"))) }
    }

    private fun hiddenParameter(parameter: KSValueParameter): Boolean =
        parameter.annotation(Names.DOC_PARAMETER)?.bool("hidden") == true ||
            parameter.name?.asString() in HIDDEN_PARAMETER_NAMES

    private fun operationId(
        controller: KSClassDeclaration,
        function: KSFunctionDeclaration,
        explicit: String?,
    ): String =
        // Always controller-qualified: a bare method name would move to another operation when a controller is added.
        explicit
            ?: (controller.simpleName.asString().replaceFirstChar(Char::lowercaseChar) + "_" + function.simpleName.asString())

    private fun validateUniqueOperationIds(operations: List<ScannedOperation>): List<ScannedOperation> {
        val seenIds = mutableMapOf<String, ScannedOperation>()
        operations.forEach { current ->
            val id = current.operation.operationId()
            val first = seenIds.putIfAbsent(id, current)
            if (first != null) {
                diagnostics.error(
                    "RISS-OPID",
                    current.function.qualified(),
                    "duplicate operationId '$id' (also used by ${first.method} ${first.path}); rename the handler or set @Operation(operationId = ...)",
                    current.function,
                )
            }
        }
        return operations
    }

    private fun mergeDuplicates(operations: List<ScannedOperation>): List<ScannedOperation> {
        val merged = mutableListOf<ScannedOperation>()
        operations.groupBy { it.method to it.path }.forEach { (_, group) ->
            if (group.size == 1) {
                merged += group[0]
                return@forEach
            }
            if (group.map { it.scopes.toSet() }.distinct().size > 1) {
                diagnostics.error("RISS-SCOPE", "handlers for the same operation must agree on scopes", group.first().function)
            }
            var operation = group.first().operation
            group.drop(1).forEach { next ->
                operation = mergeOperations(operation, next.operation)
            }
            merged += group.first().copy(
                operation = operation,
                authorized = group.all { it.authorized },
                // A single handler cannot promise behavior for the other media types.
                guidance = group.map { it.guidance }.distinct().singleOrNull().orEmpty(),
            )
        }
        return merged
    }

    private fun mergeOperations(left: Operation, right: Operation): Operation {
        val parameters = (left.parameters() + right.parameters()).distinctBy { it.name() + ":" + it.locatedIn() }
        val contents = LinkedHashMap(left.requestBody()?.content() ?: emptyMap())
        right.requestBody()?.content()?.forEach(contents::putIfAbsent)
        val requestBody = when {
            contents.isEmpty() -> left.requestBody() ?: right.requestBody()
            else -> RequestBody(
                listOfNotNull(left.requestBody()?.description(), right.requestBody()?.description())
                    .distinct()
                    .joinToString("\n")
                    .ifBlank { null },
                (left.requestBody()?.required() ?: false) || (right.requestBody()?.required() ?: false),
                contents,
            )
        }
        val responses = LinkedHashMap(left.responses())
        right.responses().forEach { (code, response) ->
            val existing = responses[code]
            if (existing == null) {
                responses[code] = response
            } else if (response.content().isNotEmpty()) {
                val mergedContent = LinkedHashMap(existing.content())
                response.content().forEach(mergedContent::putIfAbsent)
                responses[code] = Response(existing.description(), mergedContent)
            }
        }
        val summary = listOfNotNull(left.summary(), right.summary()).distinct().joinToString(" / ")
        val description = listOfNotNull(left.description(), right.description()).distinct().joinToString("\n\n")
        return Operation(
            left.operationId(),
            summary,
            description,
            (left.tags() + right.tags()).distinct(),
            parameters,
            requestBody,
            responses,
            left.security().ifEmpty { right.security() },
            left.deprecated() || right.deprecated(),
        )
    }

    private fun includedPackage(packageName: String): Boolean =
        scanPackages.isEmpty() || scanPackages.any { packageName == it || packageName.startsWith("$it.") }

    private fun deprecated(function: KSFunctionDeclaration, doc: KSAnnotation?): Boolean {
        if (doc?.bool("deprecated") == true) return true
        return function.annotations.any { annotation ->
            val name = AnnotationIndex.qualifiedName(annotation)
            name == "kotlin.Deprecated" || name == "java.lang.Deprecated"
        }
    }

    private fun ignored(annotated: KSAnnotated): Boolean =
        annotated.annotation(Names.RISS_IGNORE) != null ||
            annotated.annotation(Names.DOC_OPERATION)?.bool("hidden") == true

    private fun ignoredParameter(parameter: KSValueParameter): Boolean {
        val qualified = parameter.type.resolve().declaration.qualifiedName?.asString() ?: return false
        return qualified in IGNORED_PARAMETERS
    }

    private fun parameterObject(parameter: KSValueParameter): Boolean =
        parameter.annotation(Names.RISS_PARAMETER_OBJECT) != null ||
            parameter.annotation(Names.MODEL_ATTRIBUTE) != null

    private fun parameterName(parameter: KSValueParameter, annotationName: String): String? {
        val annotation = parameter.annotation(annotationName) ?: return null
        return annotation.string("name") ?: annotation.string("value")
    }

    private fun isFile(type: KSType): Boolean {
        val qualified = type.declaration.qualifiedName?.asString()
        if (qualified == "org.springframework.web.multipart.MultipartFile") return true
        if (qualified == "kotlin.collections.List" || qualified == "java.util.List") {
            val item = type.arguments.firstOrNull()?.type?.resolve()?.declaration?.qualifiedName?.asString()
            return item == "org.springframework.web.multipart.MultipartFile"
        }
        return false
    }

    private fun pathVariableNames(path: String): Set<String> =
        PATH_VARIABLES
            .findAll(path)
            .map { it.groupValues[1] }
            .toSet()

    private fun style(doc: KSAnnotation?): String? =
        doc?.enumName("style")?.lowercase()?.takeIf { it != "default" }

    private fun explode(doc: KSAnnotation?): Boolean? =
        when (doc?.enumName("explode")) {
            "TRUE" -> true
            "FALSE" -> false
            else -> null
        }

    private fun humanize(name: String): String =
        name.replace(CAMEL_CASE_BOUNDARY, "$1 $2")
            .replace('_', ' ')
            .lowercase()
            .replaceFirstChar(Char::uppercaseChar)

    private fun defaultDescription(code: String): String = when (code) {
        "200" -> "OK"
        "201" -> "Created"
        "202" -> "Accepted"
        "204" -> "No content"
        "400" -> "Bad request"
        "401" -> "Unauthorized"
        "403" -> "Forbidden"
        "404" -> "Not found"
        "409" -> "Conflict"
        "500" -> "Internal server error"
        else -> code
    }

    private fun normalizeRef(ref: String): String =
        if (ref.startsWith("#/")) ref else "#/schemas/$ref"

    private data class Mapping(
        val methods: Set<String>,
        val paths: List<String>,
        val consumes: List<String>,
        val produces: List<String>,
    )

    private companion object {
        val PATH_VARIABLES = Regex("""\{([^}?*:]+)[^}]*}""")
        val CAMEL_CASE_BOUNDARY = Regex("([a-z])([A-Z])")
        val VOID_TYPES = setOf(
            "kotlin.Unit",
            "java.lang.Void",
            "void",
        )
        val IGNORE_IMPLEMENTATIONS = setOf(
            "java.lang.Void",
            "void",
            "kotlin.Unit",
            "kotlin.Nothing",
        )
        val IGNORED_PARAMETERS = setOf(
            "jakarta.servlet.http.HttpServletRequest",
            "jakarta.servlet.http.HttpServletResponse",
            "jakarta.servlet.ServletRequest",
            "jakarta.servlet.ServletResponse",
            "org.springframework.web.context.request.WebRequest",
            "org.springframework.web.context.request.NativeWebRequest",
            "org.springframework.validation.BindingResult",
            "org.springframework.validation.Errors",
            "org.springframework.ui.Model",
            "org.springframework.ui.ModelMap",
            "java.security.Principal",
            "org.springframework.security.core.Authentication",
            "java.util.Locale",
            "java.util.TimeZone",
            "java.io.InputStream",
            "java.io.OutputStream",
            "kotlin.coroutines.Continuation",
            "jakarta.servlet.http.HttpSession",
            "org.springframework.web.bind.support.SessionStatus",
        )
        val HIDDEN_PARAMETER_NAMES = setOf("authentication", "session", "principal")
        val HTTP_STATUS_CODES = mapOf(
            "CONTINUE" to "100",
            "SWITCHING_PROTOCOLS" to "101",
            "PROCESSING" to "102",
            "EARLY_HINTS" to "103",
            "OK" to "200",
            "CREATED" to "201",
            "ACCEPTED" to "202",
            "NON_AUTHORITATIVE_INFORMATION" to "203",
            "NO_CONTENT" to "204",
            "RESET_CONTENT" to "205",
            "PARTIAL_CONTENT" to "206",
            "MULTI_STATUS" to "207",
            "ALREADY_REPORTED" to "208",
            "IM_USED" to "226",
            "MULTIPLE_CHOICES" to "300",
            "MOVED_PERMANENTLY" to "301",
            "FOUND" to "302",
            "SEE_OTHER" to "303",
            "NOT_MODIFIED" to "304",
            "TEMPORARY_REDIRECT" to "307",
            "PERMANENT_REDIRECT" to "308",
            "BAD_REQUEST" to "400",
            "UNAUTHORIZED" to "401",
            "PAYMENT_REQUIRED" to "402",
            "FORBIDDEN" to "403",
            "NOT_FOUND" to "404",
            "METHOD_NOT_ALLOWED" to "405",
            "NOT_ACCEPTABLE" to "406",
            "PROXY_AUTHENTICATION_REQUIRED" to "407",
            "REQUEST_TIMEOUT" to "408",
            "CONFLICT" to "409",
            "GONE" to "410",
            "LENGTH_REQUIRED" to "411",
            "PRECONDITION_FAILED" to "412",
            "CONTENT_TOO_LARGE" to "413",
            "PAYLOAD_TOO_LARGE" to "413",
            "URI_TOO_LONG" to "414",
            "UNSUPPORTED_MEDIA_TYPE" to "415",
            "REQUESTED_RANGE_NOT_SATISFIABLE" to "416",
            "EXPECTATION_FAILED" to "417",
            "I_AM_A_TEAPOT" to "418",
            "UNPROCESSABLE_CONTENT" to "422",
            "UNPROCESSABLE_ENTITY" to "422",
            "LOCKED" to "423",
            "FAILED_DEPENDENCY" to "424",
            "TOO_EARLY" to "425",
            "UPGRADE_REQUIRED" to "426",
            "PRECONDITION_REQUIRED" to "428",
            "TOO_MANY_REQUESTS" to "429",
            "REQUEST_HEADER_FIELDS_TOO_LARGE" to "431",
            "UNAVAILABLE_FOR_LEGAL_REASONS" to "451",
            "INTERNAL_SERVER_ERROR" to "500",
            "NOT_IMPLEMENTED" to "501",
            "BAD_GATEWAY" to "502",
            "SERVICE_UNAVAILABLE" to "503",
            "GATEWAY_TIMEOUT" to "504",
            "HTTP_VERSION_NOT_SUPPORTED" to "505",
            "VARIANT_ALSO_NEGOTIATES" to "506",
            "INSUFFICIENT_STORAGE" to "507",
            "LOOP_DETECTED" to "508",
            "BANDWIDTH_LIMIT_EXCEEDED" to "509",
            "NOT_EXTENDED" to "510",
            "NETWORK_AUTHENTICATION_REQUIRED" to "511",
        )
    }
}
