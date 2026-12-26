package no.beint.riss.compiler

import no.beint.riss.model.MediaType
import no.beint.riss.model.Parameter
import no.beint.riss.model.RequestBody
import no.beint.riss.model.Response
import no.beint.riss.model.Schema
import no.beint.riss.model.SecurityRequirement
import no.beint.riss.model.SecurityScheme
import no.beint.riss.model.Server
import java.math.BigDecimal
import java.math.BigInteger

internal class SharedFields(
    parameters: List<Parameter> = emptyList(),
    defaults: Map<String, Response> = emptyMap(),
    val requiredFor: Map<String, List<String>> = emptyMap(),
    val scopeHeaders: Map<String, String> = emptyMap(),
) {
    private val key = Regex("[A-Za-z0-9._-]+")
    val headers = parameters.groupBy { it.name() }
        .filter { (name, values) -> key.matches(name) && values.size == 1 }
        .mapValues { it.value.single() }
    val responses = defaults.filterKeys(key::matches)

    fun isShared(parameter: Parameter) = headers[parameter.name()] === parameter
}

internal abstract class ContractFields {
    protected fun server(server: Server) = obj("url" to server.url(), "description" to server.description())

    protected fun security(requirement: SecurityRequirement) = mapOf(requirement.name() to requirement.scopes())

    protected fun securityScheme(scheme: SecurityScheme) = obj(
        "type" to scheme.type(),
        "description" to scheme.description(),
        "scheme" to scheme.scheme(),
        "bearerFormat" to scheme.bearerFormat(),
        "name" to scheme.name(),
        "in" to scheme.`in`(),
    )

    protected fun parameter(parameter: Parameter): Map<String, Any> {
        val paramSchema = parameter.schema().let { s ->
            if (parameter.description() != null && s.description() == parameter.description()) {
                s.toBuilder().description(null).build()
            } else {
                s
            }
        }
        return obj(
            "name" to parameter.name(),
            "in" to parameter.locatedIn(),
            "description" to parameter.description(),
            "required" to parameter.required(),
            "style" to parameter.style(),
            "explode" to parameter.explode(),
            "example" to literal(parameter.example(), paramSchema.types()),
            "schema" to schema(paramSchema),
        )
    }

    protected fun requestBody(body: RequestBody) = obj(
        "description" to body.description(),
        "required" to body.required(),
        "content" to content(body.content()),
    )

    protected fun response(response: Response) = obj(
        "description" to response.description(),
        "content" to response.content().takeIf { it.isNotEmpty() }?.let(::content),
    )

    protected fun content(content: Map<String, MediaType>) =
        content.mapValues { (type, media) ->
            // Outside JSON the bytes are the body itself, not a base64 string.
            val schema = media.schema().takeUnless { "json" !in type && it.format() == "byte" }
                ?: media.schema().toBuilder().format("binary").build()
            obj("schema" to schema(schema), "example" to literal(media.example(), schema.types()))
        }

    protected fun schema(schema: Schema): Map<String, Any> {
        if (schema.ref() != null && schema.anyOf().isEmpty() && schema.oneOf().isEmpty()) {
            return obj(
                "\$ref" to schema.ref(),
                "description" to schema.description(),
                "default" to schema.defaultValue(),
                "example" to schema.example(),
            )
        }
        val types = schema.types()
        return obj(
            "description" to schema.description(),
            "type" to when {
                types.size == 1 -> types.first()
                types.size > 1 -> types
                else -> null
            },
            "format" to schema.format(),
            "pattern" to schema.pattern(),
            "minLength" to schema.minLength(),
            "maxLength" to schema.maxLength(),
            "minimum" to schema.minimum(),
            "exclusiveMinimum" to schema.exclusiveMinimum(),
            "maximum" to schema.maximum(),
            "exclusiveMaximum" to schema.exclusiveMaximum(),
            "multipleOf" to schema.multipleOf(),
            "minItems" to schema.minItems(),
            "maxItems" to schema.maxItems(),
            "minProperties" to schema.minProperties(),
            "maxProperties" to schema.maxProperties(),
            "enum" to schema.enumValues().ifEmpty { null }?.let { values ->
                val typed = values.map { literal(it, types) }
                if ("null" in types) typed + null else typed
            },
            "default" to literal(schema.defaultValue(), types),
            "example" to literal(schema.example(), types),
            "items" to schema.items()?.let(::schema),
            "properties" to schema.properties().mapValues { (_, property) -> schema(property) }.ifEmpty { null },
            "required" to schema.required().ifEmpty { null },
            "additionalProperties" to when {
                schema.additionalProperties() != null -> schema(schema.additionalProperties())
                schema.additionalPropertiesAllowed() != null -> schema.additionalPropertiesAllowed()
                else -> null
            },
            "oneOf" to schema.oneOf().map(::schema).ifEmpty { null },
            "anyOf" to schema.anyOf().map(::schema).ifEmpty { null },
        )
    }

    protected fun literal(value: String?, types: Collection<String> = emptyList()): Any? {
        if (value == null) return null
        if ("boolean" in types) {
            return when (value) {
                "true" -> true
                "false" -> false
                else -> value
            }
        }
        if (("integer" in types || "number" in types) && value.matches(NUMBER)) {
            return BigDecimal(value)
        }
        return value
    }

    protected fun obj(vararg entries: Pair<String, Any?>): Map<String, Any> {
        val map = linkedMapOf<String, Any>()
        entries.forEach { (key, value) ->
            if (value != null) {
                map[key] = value
            }
        }
        return map
    }

    private val NUMBER = Regex("-?(?:0|[1-9][0-9]*)(?:\\.[0-9]+)?(?:[eE][+-]?[0-9]+)?")
}

internal object CompactJsonWriter {
    fun write(value: Any?): String = buildString { appendValue(value) }

    private fun StringBuilder.appendValue(value: Any?) {
        when (value) {
            null -> append("null")
            is String -> appendString(value)
            is Boolean -> append(value)
            is Byte, is Short, is Int, is Long, is BigInteger, is BigDecimal -> append(value)
            is Float -> appendFinite(value.toDouble(), value)
            is Double -> appendFinite(value, value)
            is Map<*, *> -> appendObject(value)
            is Iterable<*> -> appendArray(value)
            else -> error("unsupported JSON value ${value::class.qualifiedName}")
        }
    }

    private fun StringBuilder.appendFinite(number: Double, value: Number) {
        require(number.isFinite()) { "JSON numbers must be finite" }
        append(value)
    }

    private fun StringBuilder.appendObject(value: Map<*, *>) {
        append('{')
        var separator = false
        value.entries.sortedBy { (key) ->
            require(key is String) { "JSON object keys must be strings" }
            key
        }.forEach { (key, item) ->
            if (separator) append(',') else separator = true
            appendString(key as String)
            append(':')
            appendValue(item)
        }
        append('}')
    }

    private fun StringBuilder.appendArray(value: Iterable<*>) {
        append('[')
        var separator = false
        value.forEach { item ->
            if (separator) append(',') else separator = true
            appendValue(item)
        }
        append(']')
    }

    private fun StringBuilder.appendString(value: String) {
        append('"')
        var index = 0
        while (index < value.length) {
            val character = value[index]
            when (character) {
                '"' -> append("\\\"")
                '\\' -> append("\\\\")
                '\b' -> append("\\b")
                '\u000c' -> append("\\f")
                '\n' -> append("\\n")
                '\r' -> append("\\r")
                '\t' -> append("\\t")
                else -> when {
                    character.code < 0x20 -> appendUnicodeEscape(character)
                    character.isHighSurrogate() &&
                        value.getOrNull(index + 1)?.isLowSurrogate() == true -> {
                        append(character)
                        append(value[++index])
                    }
                    character.isSurrogate() -> appendUnicodeEscape(character)
                    else -> append(character)
                }
            }
            index++
        }
        append('"')
    }

    private fun StringBuilder.appendUnicodeEscape(character: Char) {
        append("\\u")
        repeat(4) { shift ->
            append(HEX[(character.code shr (12 - shift * 4)) and 0x0f])
        }
    }

    private const val HEX = "0123456789abcdef"
}
