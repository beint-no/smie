package no.beint.riss.compiler

import com.google.devtools.ksp.getDeclaredProperties
import com.google.devtools.ksp.isPrivate
import com.google.devtools.ksp.symbol.ClassKind
import com.google.devtools.ksp.symbol.KSAnnotated
import com.google.devtools.ksp.symbol.KSAnnotation
import com.google.devtools.ksp.symbol.KSClassDeclaration
import com.google.devtools.ksp.symbol.KSFunctionDeclaration
import com.google.devtools.ksp.symbol.KSType
import com.google.devtools.ksp.symbol.KSTypeParameter
import com.google.devtools.ksp.symbol.KSTypeReference
import com.google.devtools.ksp.symbol.KSValueParameter
import com.google.devtools.ksp.symbol.Modifier
import com.google.devtools.ksp.symbol.Origin
import com.google.devtools.ksp.symbol.Nullability
import com.google.devtools.ksp.symbol.Variance
import no.beint.riss.model.Schema
import java.math.BigDecimal

internal enum class SchemaUsage {
    ROOT,
    NESTED,
}

internal class SchemaFactory(
    private val enumReader: EnumReader,
    private val diagnostics: Diagnostics,
    private val strict: Boolean,
) {
    private val components = linkedMapOf<String, Schema>()
    private val names = linkedMapOf<String, String>()
    private val usedNames = hashSetOf<String>()
    private val inProgress = mutableSetOf<String>()
    private val jsonValueTypes = java.util.IdentityHashMap<KSClassDeclaration, KSType?>()

    fun components(): Map<String, Schema> = java.util.Collections.unmodifiableMap(components)

    fun named(name: String, schema: Schema) {
        components[name] = schema
    }

    fun schema(
        type: KSType,
        location: String,
        vararg annotated: KSAnnotated?,
        usage: SchemaUsage = SchemaUsage.NESTED,
        bindings: Bindings = Bindings.EMPTY,
        doc: KSAnnotation? = docSchema(*annotated),
    ): Schema {
        val sources = annotated.filterNotNull()
        val resolved = unwrap(bindings.resolve(type), bindings)
        // A ref on a collection describes its items; the item recursion below applies it.
        doc?.string("ref")?.takeIf { resolved.isError || !isCollection(resolved) }?.let {
            return applyDoc(applyNullability(Schema.ref(normalizeRef(it)), type), doc)
        }
        if (resolved.isError || resolved.declaration.simpleName.asString() == "<ERROR>") {
            diagnostics.error("RISS-TYPE", location, "unresolved type", type.declaration)
            return Schema.builder().type("object").build()
        }
        val declaration = resolved.declaration
        if (declaration is KSTypeParameter || isStarLike(resolved)) {
            return untyped(resolved, location, usage, sources, doc)
        }
        val qualified = declaration.qualifiedName?.asString() ?: declaration.simpleName.asString()
        if (qualified in ANY_TYPES || qualified in JSON_TREES) {
            return untyped(resolved, location, usage, sources, doc, qualified)
        }
        if (isCollection(resolved)) {
            val arrayAnnotation = sources.firstNotNullOfOrNull { it.annotation(Names.DOC_ARRAY_SCHEMA) }
            val outerDoc = sources.firstNotNullOfOrNull { it.annotation(Names.DOC_SCHEMA) }
                ?: arrayAnnotation?.annotation("arraySchema")
                ?: doc.takeIf { arrayAnnotation == null }
            val itemDoc = arrayAnnotation?.annotation("schema")
            val itemRef = outerDoc?.string("ref")
            val argument = resolved.arguments.firstOrNull()
            val itemType = argument?.takeUnless { it.variance == Variance.STAR }?.type
            val items = when {
                itemType != null -> {
                    val resolvedItem = itemType.resolve()
                    val directItemDoc = docSchema(itemType) ?: itemDoc
                    if (directItemDoc == null && itemRef != null) {
                        applyNullability(Schema.ref(normalizeRef(itemRef)), resolvedItem)
                    } else {
                        schema(resolvedItem, location, itemType, bindings = bindings, doc = directItemDoc)
                    }
                }
                itemRef != null -> Schema.ref(normalizeRef(itemRef))
                else -> Schema.unconstrained()
            }
            return applyNullability(
                applyConstraints(Schema.builder().type("array").items(items).build(), sources, outerDoc),
                resolved,
            )
        }
        asMap(resolved)?.let { map ->
            val valueRef = map.valueRef
            val value = valueRef?.resolve()?.let { bindings.resolve(it) }
            val valueName = value?.declaration?.qualifiedName?.asString()
            val additional = when {
                value == null || value.declaration is KSTypeParameter || valueName in ANY_TYPES || valueName in JSON_TREES ->
                    Schema.builder().type("object").additionalPropertiesAllowed(true).build()
                else ->
                    Schema.builder()
                        .type("object")
                        .additionalProperties(schema(value, location, valueRef, bindings = bindings))
                        .build()
            }
            return applyNullability(applyConstraints(additional, sources, doc), resolved)
        }
        primitive(qualified)?.let { primitive ->
            return applyNullability(applyConstraints(primitive, sources, doc), resolved)
        }
        val classDeclaration = declaration as? KSClassDeclaration
            ?: run {
                diagnostics.error("RISS-TYPE", location, "unsupported type $qualified", declaration)
                return Schema.builder().type("object").build()
            }
        if (Modifier.VALUE in classDeclaration.modifiers || Modifier.INLINE in classDeclaration.modifiers) {
            val underlying = classDeclaration.primaryConstructor?.parameters?.singleOrNull()?.type?.resolve()
            if (underlying != null) {
                return applyNullability(
                    schema(
                        underlying, location, classDeclaration, *sources.toTypedArray(), usage = usage, bindings = bindings,
                        doc = docSchema(classDeclaration) ?: doc,
                    ),
                    resolved,
                )
            }
        }
        jsonValueType(classDeclaration)?.let { valueType ->
            if (classDeclaration.classKind != ClassKind.ENUM_CLASS) {
                return applyNullability(schema(valueType, location, classDeclaration, bindings = bindings), resolved)
            }
        }
        if (classDeclaration.classKind == ClassKind.ENUM_CLASS) {
            return applyNullability(enumSchema(classDeclaration, location, doc), resolved)
        }
        if (Modifier.SEALED in classDeclaration.modifiers) {
            return applyRefMetadata(
                applyNullability(sealedSchema(classDeclaration, location, resolved, bindings), resolved),
                doc,
            )
        }
        val implementation = doc?.type("implementation")
        val implementationName = implementation?.declaration?.qualifiedName?.asString()
        if (implementation != null &&
            implementationName != null &&
            implementationName != qualified &&
            implementationName !in IGNORE_IMPLEMENTATIONS
        ) {
            return schema(implementation, location, *sources.toTypedArray(), usage = usage, bindings = bindings, doc = doc)
        }
        val nextBindings = bindings.enter(classDeclaration, resolved)
        val name = componentName(classDeclaration, resolved, nextBindings)
        if (name in inProgress || name in components) {
            return applyRefMetadata(applyNullability(Schema.ref(componentRef(name)), resolved), doc)
        }
        inProgress += name
        val built = objectSchema(classDeclaration, location, nextBindings)
        components.putIfAbsent(name, built)
        inProgress -= name
        return applyRefMetadata(applyNullability(Schema.ref(componentRef(name)), resolved), doc)
    }

    fun unwrap(type: KSType, bindings: Bindings = Bindings.EMPTY): KSType {
        val qualified = type.declaration.qualifiedName?.asString() ?: return type
        if (qualified in WRAPPERS && type.arguments.isNotEmpty()) {
            val inner = type.arguments.first().type?.resolve() ?: return type
            return unwrap(bindings.resolve(inner), bindings)
        }
        return type
    }

    private fun untyped(
        type: KSType,
        location: String,
        usage: SchemaUsage,
        sources: List<KSAnnotated>,
        doc: KSAnnotation?,
        qualified: String? = type.declaration.qualifiedName?.asString(),
    ): Schema {
        if (usage == SchemaUsage.ROOT &&
            strict &&
            qualified in ANY_TYPES
        ) {
            diagnostics.error(
                "RISS-TYPE",
                location,
                "public contract cannot use $qualified as a request or response type",
                type.declaration,
            )
        }
        return applyNullability(applyConstraints(Schema.unconstrained(), sources, doc), type)
    }

    private fun sealedSchema(
        declaration: KSClassDeclaration,
        location: String,
        type: KSType,
        bindings: Bindings,
    ): Schema {
        val nextBindings = bindings.enter(declaration, type)
        val name = componentName(declaration, type, nextBindings)
        if (name in inProgress || name in components) {
            return Schema.ref(componentRef(name))
        }
        inProgress += name
        val subtypes = declaration.getSealedSubclasses().toList()
        if (subtypes.isEmpty()) {
            diagnostics.error(
                "RISS-SCHEMA",
                location,
                "${declaration.qualified()} is sealed but has no visible subclasses",
                declaration,
            )
            inProgress -= name
            return Schema.builder().type("object").build()
        }
        val variants = subtypes.map { subtype ->
            schema(
                declaredType(subtype),
                "${declaration.qualified()}.${subtype.simpleName.asString()}",
                bindings = nextBindings,
            )
        }
        val built = Schema.builder()
            .description(docSchema(declaration)?.string("description"))
            .oneOf(variants)
            .build()
        components.putIfAbsent(name, built)
        inProgress -= name
        return Schema.ref(componentRef(name))
    }

    private fun declaredType(declaration: KSClassDeclaration): KSType =
        if (declaration.typeParameters.isEmpty()) {
            declaration.asType(emptyList())
        } else {
            declaration.asStarProjectedType()
        }

    private fun objectSchema(declaration: KSClassDeclaration, location: String, bindings: Bindings): Schema {
        val builder = Schema.builder().type("object")
        docSchema(declaration)?.string("description")?.let(builder::description)
        val properties = properties(declaration)
        properties.forEach { property ->
            val propertyLocation = "${declaration.qualified()}.${property.name}"
            val schema = schema(
                property.type,
                propertyLocation,
                *property.annotated.toTypedArray(),
                bindings = bindings,
            )
            builder.property(property.name, if (property.annotated.any(::validatedNonNull)) schema.nonNull() else schema)
            if (property.required) {
                builder.require(property.name)
            }
        }
        if (properties.isEmpty() &&
            strict &&
            (declaration.classKind == ClassKind.CLASS || declaration.classKind == ClassKind.INTERFACE)
        ) {
            diagnostics.error(
                "RISS-SCHEMA",
                location,
                "${declaration.qualified()} has no serialisable properties",
                declaration,
            )
        }
        return builder.build()
    }

    private fun enumSchema(
        declaration: KSClassDeclaration,
        location: String,
        doc: KSAnnotation?,
    ): Schema {
        val jsonValue = jsonValueType(declaration)
        val propertyName = jsonValuePropertyName(declaration)
        val values = if (propertyName != null) {
            enumReader.values(declaration, propertyName, null, null, location)
        } else {
            declaration.declarations
                .filterIsInstance<KSClassDeclaration>()
                .filter { it.classKind == ClassKind.ENUM_ENTRY }
                .map { entry ->
                    entry.annotation(Names.JSON_PROPERTY)?.string("value")
                        ?: entry.simpleName.asString()
                }
                .toList()
        }
        val builder = Schema.builder()
            .type(primitiveKind(jsonValue?.declaration?.qualifiedName?.asString()) ?: "string")
            .enumValues(values)
        (doc?.string("description") ?: docSchema(declaration)?.string("description"))?.let(builder::description)
        return builder.build()
    }

    private fun properties(declaration: KSClassDeclaration, seen: MutableSet<String> = mutableSetOf()): List<PropertyModel> {
        if (!seen.add(declaration.qualified())) {
            return emptyList()
        }
        val own = ownProperties(declaration)
        val inherited = declaration.superTypes.flatMap { annotation ->
            val superType = annotation.resolve()
            val superDeclaration = superType.declaration as? KSClassDeclaration ?: return@flatMap emptyList()
            if (superDeclaration.classKind != ClassKind.CLASS) return@flatMap emptyList()
            if (superDeclaration.qualified() in SKIP_SUPERTYPES) return@flatMap emptyList()
            properties(superDeclaration, seen)
        }
        val names = own.map { it.name }.toSet()
        return own + inherited.filter { it.name !in names }
    }

    private fun ownProperties(declaration: KSClassDeclaration): List<PropertyModel> {
        val constructor = declaration.primaryConstructor
        if (constructor != null && constructor.parameters.isNotEmpty()) {
            val properties = declaration.getDeclaredProperties().associateBy { it.simpleName.asString() }
            return constructor.parameters.mapNotNull { parameter ->
                val rawName = parameter.name?.asString() ?: return@mapNotNull null
                val property = properties[rawName]
                val sources = listOfNotNull(parameter, property, property?.getter)
                val name = jsonName(sources, rawName)
                if (sources.any(::ignored) || ignoredName(name)) return@mapNotNull null
                val type = parameter.type.resolve()
                PropertyModel(
                    name = name,
                    type = type,
                    required = required(sources, type, parameter),
                    annotated = sources,
                )
            }
        }
        return declaration.getDeclaredProperties().mapNotNull { property ->
            val sources = listOfNotNull(property, property.getter)
            val name = jsonName(sources, property.simpleName.asString())
            if (sources.any(::ignored) || ignoredName(name) || property.modifiers.contains(Modifier.JAVA_STATIC)) {
                return@mapNotNull null
            }
            // Jackson does not see a private Kotlin property unless it is named explicitly. A Java field is private behind its accessors.
            if (property.origin == Origin.KOTLIN && property.isPrivate() && sources.none { has(it, Names.JSON_PROPERTY) }) {
                return@mapNotNull null
            }
            val type = property.type.resolve()
            PropertyModel(name, type, required(sources, type, null), sources)
        }.toList()
    }

    private fun validatedNonNull(source: KSAnnotated): Boolean =
        source.hasAny(Names.NOT_NULL_ANNOTATIONS) ||
            source.hasAny(Names.NOT_BLANK_ANNOTATIONS) ||
            source.hasAny(Names.NOT_EMPTY_ANNOTATIONS)

    /** Bean validation rejects null for this property, so the schema must not offer it. */
    private fun Schema.nonNull(): Schema = when {
        anyOf().size == 2 && anyOf().any { it.types() == listOf("null") } ->
            anyOf().first { it.types() != listOf("null") }.let { other ->
                val builder = other.toBuilder()
                description()?.let(builder::description)
                defaultValue()?.let(builder::defaultValue)
                example()?.let(builder::example)
                builder.build()
            }
        "null" in types() && types().size > 1 -> toBuilder().types(types().filter { it != "null" }).build()
        else -> this
    }

    private fun required(sources: List<KSAnnotated>, type: KSType, parameter: KSValueParameter?): Boolean {
        if (sources.any(::validatedNonNull)) {
            return true
        }
        when (sources.firstNotNullOfOrNull { it.annotation(Names.DOC_SCHEMA)?.enumName("requiredMode") }) {
            "REQUIRED" -> return true
            "NOT_REQUIRED" -> return false
        }
        if (type.nullability == Nullability.NULLABLE) {
            return false
        }
        if (parameter?.hasDefault == true) {
            return false
        }
        return type.nullability == Nullability.NOT_NULL
    }

    private fun jsonName(sources: List<KSAnnotated>, fallback: String): String =
        sources.firstNotNullOfOrNull { it.annotation(Names.JSON_PROPERTY)?.string("value") } ?: fallback

    private fun ignored(annotated: KSAnnotated): Boolean =
        has(annotated, Names.JSON_IGNORE) ||
            annotated.annotation(Names.DOC_SCHEMA)?.bool("hidden") == true

    private fun ignoredName(name: String): Boolean =
        name == "Companion" || COMPONENT_PROPERTY.matches(name)

    private fun has(annotated: KSAnnotated, name: String): Boolean = annotated.annotation(name) != null

    private fun applyNullability(schema: Schema, type: KSType): Schema =
        if (type.nullability == Nullability.NULLABLE) schema.nullable() else schema

    private fun applyRefMetadata(schema: Schema, doc: KSAnnotation?): Schema {
        doc ?: return schema
        val description = doc.string("description")
        val defaultValue = doc.string("defaultValue")
        val example = doc.string("example")
        if (description == null && defaultValue == null && example == null) return schema
        val builder = schema.toBuilder()
        description?.let(builder::description)
        defaultValue?.let(builder::defaultValue)
        example?.let(builder::example)
        return builder.build()
    }

    private fun applyConstraints(
        schema: Schema,
        sources: List<KSAnnotated>,
        doc: KSAnnotation?,
    ): Schema {
        val next = applyDoc(schema, doc)
        if (sources.isEmpty()) return next
        val builder = next.toBuilder()
        val types = next.types()
        var minLength = next.minLength()
        var minItems = next.minItems()
        var minProperties = next.minProperties()
        sources.firstNotNullOfOrNull { it.annotationAny(Names.SIZE_ANNOTATIONS) }?.let { size ->
            val min = size.int("min")?.takeIf { it > 0 }
            val max = size.int("max")?.takeIf { it < Int.MAX_VALUE }
            if ("string" in types) {
                min?.let { minLength = maxOf(minLength ?: 0, it) }
                max?.let(builder::maxLength)
            }
            if ("array" in types) {
                min?.let { minItems = maxOf(minItems ?: 0, it) }
                max?.let(builder::maxItems)
            }
            if ("object" in types) {
                min?.let { minProperties = maxOf(minProperties ?: 0, it) }
                max?.let(builder::maxProperties)
            }
        }
        if (sources.any { it.hasAny(Names.NOT_BLANK_ANNOTATIONS) } && "string" in types) {
            minLength = maxOf(minLength ?: 0, 1)
        }
        if (sources.any { it.hasAny(Names.NOT_EMPTY_ANNOTATIONS) }) {
            if ("string" in types) minLength = maxOf(minLength ?: 0, 1)
            if ("array" in types) minItems = maxOf(minItems ?: 0, 1)
            if ("object" in types) minProperties = maxOf(minProperties ?: 0, 1)
        }
        minLength?.let(builder::minLength)
        minItems?.let(builder::minItems)
        minProperties?.let(builder::minProperties)
        sources.firstNotNullOfOrNull { it.annotationAny(Names.MIN_ANNOTATIONS)?.long("value") }?.let {
            builder.minimum(BigDecimal.valueOf(it))
        }
        sources.firstNotNullOfOrNull { it.annotationAny(Names.MAX_ANNOTATIONS)?.long("value") }?.let {
            builder.maximum(BigDecimal.valueOf(it))
        }
        sources.firstNotNullOfOrNull { it.annotationAny(Names.DECIMAL_MIN_ANNOTATIONS) }?.let { annotation ->
            annotation.string("value")?.let { value ->
                if (annotation.bool("inclusive") == false) {
                    builder.exclusiveMinimum(BigDecimal(value))
                } else {
                    builder.minimum(BigDecimal(value))
                }
            }
        }
        sources.firstNotNullOfOrNull { it.annotationAny(Names.DECIMAL_MAX_ANNOTATIONS) }?.let { annotation ->
            annotation.string("value")?.let { value ->
                if (annotation.bool("inclusive") == false) {
                    builder.exclusiveMaximum(BigDecimal(value))
                } else {
                    builder.maximum(BigDecimal(value))
                }
            }
        }
        sources.firstNotNullOfOrNull { it.annotationAny(Names.PATTERN_ANNOTATIONS)?.string("regexp") }?.let {
            builder.pattern(it)
        }
        if (sources.any { it.hasAny(Names.EMAIL_ANNOTATIONS) }) {
            builder.format("email")
        }
        if (sources.any { it.hasAny(Names.POSITIVE_ANNOTATIONS) }) {
            if ("integer" in types) {
                builder.minimum(BigDecimal.ONE)
            } else {
                builder.exclusiveMinimum(BigDecimal.ZERO)
            }
        }
        if (sources.any { it.hasAny(Names.POSITIVE_OR_ZERO_ANNOTATIONS) }) {
            builder.minimum(BigDecimal.ZERO)
        }
        if (sources.any { it.hasAny(Names.NEGATIVE_ANNOTATIONS) }) {
            if ("integer" in types) {
                builder.maximum(BigDecimal.valueOf(-1))
            } else {
                builder.exclusiveMaximum(BigDecimal.ZERO)
            }
        }
        if (sources.any { it.hasAny(Names.NEGATIVE_OR_ZERO_ANNOTATIONS) }) {
            builder.maximum(BigDecimal.ZERO)
        }
        return builder.build()
    }

    private fun applyDoc(
        schema: Schema,
        doc: KSAnnotation?,
    ): Schema {
        doc ?: return schema
        val builder = schema.toBuilder()
        doc.string("description")?.let(builder::description)
        doc.string("example")?.let(builder::example)
        doc.string("format")?.let(builder::format)
        doc.string("pattern")?.let(builder::pattern)
        doc.string("defaultValue")?.let(builder::defaultValue)
        doc.int("minLength")?.takeIf { it > 0 }?.let(builder::minLength)
        doc.int("maxLength")?.takeIf { it > 0 && it < Int.MAX_VALUE }?.let(builder::maxLength)
        doc.string("minimum")?.let { builder.minimum(BigDecimal(it)) }
        doc.string("maximum")?.let { builder.maximum(BigDecimal(it)) }
        doc.double("multipleOf")?.takeIf { it > 0 }?.let { builder.multipleOf(BigDecimal.valueOf(it)) }
        val allowable = doc.strings("allowableValues")
        if (allowable.isNotEmpty()) {
            builder.enumValues(allowable)
        }
        return builder.build()
    }

    private fun primitive(qualified: String): Schema? {
        primitiveArrays(qualified)?.let { return it }
        val kind = primitiveKind(qualified) ?: return when (qualified) {
            "org.springframework.web.multipart.MultipartFile",
            "jakarta.servlet.http.Part",
            "org.springframework.core.io.Resource",
            -> Schema.builder().type("string").format("binary").build()
            else -> null
        }
        val builder = Schema.builder().type(kind)
        when (qualified) {
            "kotlin.Int", "java.lang.Integer", "int" -> builder.format("int32")
            "kotlin.Long", "java.lang.Long", "long" -> builder.format("int64")
            "kotlin.Float", "java.lang.Float", "float" -> builder.format("float")
            "kotlin.Double", "java.lang.Double", "double" -> builder.format("double")
            "java.util.UUID" -> builder.format("uuid")
            "java.net.URI", "java.net.URL" -> builder.format("uri")
            "java.time.LocalDate", "java.sql.Date" -> builder.format("date")
            "java.time.LocalTime", "java.time.OffsetTime" -> builder.format("time")
            "java.time.Instant",
            "java.time.OffsetDateTime",
            "java.time.ZonedDateTime",
            "java.time.LocalDateTime",
            "java.util.Date",
            "java.sql.Timestamp",
            "kotlin.time.Instant",
            -> builder.format("date-time")
            "kotlin.ByteArray", "byte[]" -> builder.format("byte")
        }
        if (qualified == "java.time.YearMonth") {
            builder.pattern("^\\d{4}-\\d{2}$")
        }
        return builder.build()
    }

    private fun primitiveKind(qualified: String?): String? = when (qualified) {
        "kotlin.String", "java.lang.String", "kotlin.Char", "java.lang.Character", "char" -> "string"
        "kotlin.Boolean", "java.lang.Boolean", "boolean" -> "boolean"
        "kotlin.Int", "java.lang.Integer", "int",
        "kotlin.Long", "java.lang.Long", "long",
        "kotlin.Short", "java.lang.Short", "short",
        "kotlin.Byte", "java.lang.Byte", "byte",
        "java.math.BigInteger",
        -> "integer"
        "kotlin.Double", "java.lang.Double", "double",
        "kotlin.Float", "java.lang.Float", "float",
        "java.math.BigDecimal",
        "java.lang.Number",
        -> "number"
        "java.util.UUID",
        "java.net.URI",
        "java.net.URL",
        "java.time.LocalDate",
        "java.time.LocalTime",
        "java.time.LocalDateTime",
        "java.time.Instant",
        "java.time.OffsetDateTime",
        "java.time.OffsetTime",
        "java.time.ZonedDateTime",
        "java.time.Year",
        "java.time.YearMonth",
        "java.time.Duration",
        "java.time.Period",
        "java.util.Date",
        "java.sql.Date",
        "java.sql.Timestamp",
        "kotlin.time.Instant",
        "kotlin.ByteArray",
        "byte[]",
        -> "string"
        else -> null
    }

    private fun primitiveArrays(qualified: String): Schema? {
        val items = when (qualified) {
            "kotlin.IntArray" -> Schema.builder().type("integer").format("int32").build()
            "kotlin.LongArray" -> Schema.builder().type("integer").format("int64").build()
            "kotlin.ShortArray" -> Schema.builder().type("integer").build()
            "kotlin.DoubleArray" -> Schema.builder().type("number").format("double").build()
            "kotlin.FloatArray" -> Schema.builder().type("number").format("float").build()
            "kotlin.BooleanArray" -> Schema.builder().type("boolean").build()
            "kotlin.CharArray" -> Schema.builder().type("string").build()
            else -> null
        } ?: return null
        return Schema.builder().type("array").items(items).build()
    }

    private fun isCollection(type: KSType): Boolean =
        classifierIn(type, COLLECTION_TYPES) ||
            type.declaration.simpleName.asString().endsWith("Array") && type.arguments.isNotEmpty()

    private fun asMap(type: KSType): MapArgs? {
        if (!classifierIn(type, MAP_TYPES)) return null
        val key = typeArgument(type, 0)
        val keyName = key?.declaration?.qualifiedName?.asString()
        if (key != null && keyName != "kotlin.String" && keyName != "java.lang.String" && key.declaration !is KSTypeParameter) {
            diagnostics.error(
                "RISS-TYPE",
                null,
                "${type.declaration.qualifiedName?.asString()} keys must be String",
                type.declaration,
            )
        }
        val valueRef = type.arguments.getOrNull(1)?.takeUnless { it.variance == Variance.STAR }?.type
        return MapArgs(valueRef = valueRef)
    }

    private fun classifierIn(type: KSType, names: Set<String>): Boolean {
        val qualified = type.declaration.qualifiedName?.asString() ?: return false
        if (qualified in names) return true
        val declaration = type.declaration as? KSClassDeclaration ?: return false
        return declaration.superTypes.any { annotation ->
            annotation.resolve().declaration.qualifiedName?.asString() in names
        }
    }

    private fun typeArgument(type: KSType, index: Int): KSType? {
        val argument = type.arguments.getOrNull(index) ?: return null
        if (argument.variance == Variance.STAR || argument.type == null) return null
        return argument.type?.resolve()
    }

    private fun isStarLike(type: KSType): Boolean {
        val name = type.declaration.simpleName.asString()
        return name == "*" || name == "<STAR>"
    }

    private fun jsonValueType(declaration: KSClassDeclaration): KSType? {
        if (jsonValueTypes.containsKey(declaration)) return jsonValueTypes[declaration]
        return readJsonValueType(declaration).also { jsonValueTypes[declaration] = it }
    }

    private fun readJsonValueType(declaration: KSClassDeclaration): KSType? {
        declaration.getDeclaredProperties().forEach { property ->
            if (hasJsonValue(property) || property.getter?.let(::hasJsonValue) == true) {
                return property.type.resolve()
            }
        }
        declaration.declarations.filterIsInstance<KSFunctionDeclaration>().forEach { function ->
            if (has(function, Names.JSON_VALUE)) {
                return function.returnType?.resolve()
            }
        }
        return null
    }

    private fun jsonValuePropertyName(declaration: KSClassDeclaration): String? =
        declaration.getDeclaredProperties()
            .firstOrNull { hasJsonValue(it) || it.getter?.let(::hasJsonValue) == true }
            ?.simpleName
            ?.asString()
            ?: declaration.primaryConstructor
                ?.parameters
                ?.firstOrNull(::hasJsonValue)
                ?.name
                ?.asString()

    private fun hasJsonValue(annotated: KSAnnotated): Boolean = has(annotated, Names.JSON_VALUE)

    private fun componentName(declaration: KSClassDeclaration, type: KSType, bindings: Bindings): String {
        val identity = declaration.qualified() + specializationKey(declaration, type, bindings)
        names[identity]?.let { return it }
        val docName = docSchema(declaration)?.string("name")
        val base = docName ?: declaration.simpleName.asString()
        val specialized = specialize(base, declaration, type, bindings)
        val chosen = uniqueName(specialized)
        names[identity] = chosen
        usedNames += chosen
        return chosen
    }

    private fun specialize(
        base: String,
        declaration: KSClassDeclaration,
        type: KSType,
        bindings: Bindings,
    ): String {
        if (declaration.typeParameters.isEmpty()) return base
        val args = declaration.typeParameters.mapIndexed { index, parameter ->
            val bound = typeArgument(type, index)?.let(bindings::resolve) ?: bindings.get(parameter.name.asString())
            typeArgName(bound, bindings)
        }
        return if (args.all { it == "Any" }) base else base + args.joinToString("") { "_$it" }
    }

    private fun specializationKey(
        declaration: KSClassDeclaration,
        type: KSType,
        bindings: Bindings,
    ): String {
        if (declaration.typeParameters.isEmpty()) return ""
        return declaration.typeParameters.mapIndexed { index, parameter ->
            val bound = typeArgument(type, index)?.let(bindings::resolve) ?: bindings.get(parameter.name.asString())
            typeArgName(bound, bindings)
        }.joinToString(",", prefix = "<", postfix = ">")
    }

    private fun typeArgName(type: KSType?, bindings: Bindings): String {
        if (type == null || type.declaration is KSTypeParameter) return "Any"
        val qualified = type.declaration.qualifiedName?.asString()
        if (qualified in ANY_TYPES || qualified in JSON_TREES) return "Any"
        val simple = type.declaration.simpleName.asString()
        val args = type.arguments.mapNotNull { argument ->
            if (argument.variance == Variance.STAR || argument.type == null) {
                "Any"
            } else {
                typeArgName(bindings.resolve(argument.type!!.resolve()), bindings)
            }
        }
        return if (args.isEmpty()) simple else simple + args.joinToString("") { "_$it" }
    }

    private fun uniqueName(preferred: String): String {
        if (preferred !in components && preferred !in usedNames) {
            return preferred
        }
        var index = 2
        var next = "${preferred}_$index"
        while (next in components || next in usedNames) {
            index++
            next = "${preferred}_$index"
        }
        return next
    }

    private fun docSchema(vararg annotated: KSAnnotated?): KSAnnotation? =
        annotated.filterNotNull().firstNotNullOfOrNull { source ->
            source.annotation(Names.DOC_SCHEMA)
                ?: source.annotation(Names.DOC_ARRAY_SCHEMA)?.annotation("schema")
        }

    private fun normalizeRef(ref: String): String =
        if (ref.startsWith("#/")) ref else "#/schemas/$ref"

    private fun componentRef(name: String): String = "#/schemas/$name"

    internal class Bindings(
        private val map: Map<String, KSType>,
    ) {
        fun resolve(type: KSType): KSType {
            val declaration = type.declaration
            if (declaration is KSTypeParameter) {
                val bound = map[declaration.name.asString()] ?: return type
                return if (type.isMarkedNullable) bound.makeNullable() else bound
            }
            return type
        }

        fun get(name: String): KSType? = map[name]

        fun enter(declaration: KSClassDeclaration, type: KSType): Bindings {
            if (declaration.typeParameters.isEmpty()) return this
            val next = LinkedHashMap(map)
            declaration.typeParameters.forEachIndexed { index, parameter ->
                val argument = type.arguments.getOrNull(index)
                val argumentType = argument?.type?.resolve()
                val resolved = when {
                    argument == null || argument.variance == Variance.STAR || argumentType == null -> null
                    argumentType.declaration is KSTypeParameter ->
                        map[(argumentType.declaration as KSTypeParameter).name.asString()]
                    else -> argumentType
                }
                if (resolved != null && resolved.declaration !is KSTypeParameter) {
                    next[parameter.name.asString()] = resolved
                } else {
                    next.remove(parameter.name.asString())
                }
            }
            return Bindings(next)
        }

        companion object {
            val EMPTY = Bindings(emptyMap())
        }
    }

    private data class PropertyModel(
        val name: String,
        val type: KSType,
        val required: Boolean,
        val annotated: List<KSAnnotated>,
    )

    private data class MapArgs(val valueRef: KSTypeReference?)

    private companion object {
        val COMPONENT_PROPERTY = Regex("component\\d+")
        val IGNORE_IMPLEMENTATIONS = setOf(
            "java.lang.Void",
            "void",
            "kotlin.Unit",
            "kotlin.Nothing",
        )
        val ANY_TYPES = setOf(
            "kotlin.Any",
            "java.lang.Object",
            "kotlin.Nothing",
        )
        val JSON_TREES = setOf(
            "com.fasterxml.jackson.databind.JsonNode",
            "com.fasterxml.jackson.databind.node.ObjectNode",
            "com.fasterxml.jackson.databind.node.ArrayNode",
            "tools.jackson.databind.JsonNode",
            "tools.jackson.databind.node.ObjectNode",
            "tools.jackson.databind.node.ArrayNode",
        )
        val SKIP_SUPERTYPES = setOf(
            "kotlin.Any",
            "java.lang.Object",
            "java.lang.Record",
            "java.lang.Enum",
            "kotlin.Enum",
        )
        val WRAPPERS = setOf(
            "org.springframework.http.ResponseEntity",
            "org.springframework.http.HttpEntity",
            "org.springframework.http.RequestEntity",
            "java.util.Optional",
            "kotlin.Result",
            "java.util.concurrent.CompletableFuture",
            "java.util.concurrent.CompletionStage",
            "reactor.core.publisher.Mono",
        )
        val COLLECTION_TYPES = setOf(
            "kotlin.collections.List",
            "kotlin.collections.MutableList",
            "kotlin.collections.Set",
            "kotlin.collections.MutableSet",
            "kotlin.collections.Collection",
            "kotlin.collections.MutableCollection",
            "kotlin.collections.Iterable",
            "kotlin.Array",
            "java.util.List",
            "java.util.Set",
            "java.util.Collection",
            "java.lang.Iterable",
            "java.util.ArrayList",
            "java.util.LinkedList",
            "java.util.HashSet",
            "java.util.LinkedHashSet",
            "java.util.TreeSet",
            "java.util.NavigableSet",
            "java.util.SortedSet",
        )
        val MAP_TYPES = setOf(
            "kotlin.collections.Map",
            "kotlin.collections.MutableMap",
            "java.util.Map",
            "java.util.HashMap",
            "java.util.LinkedHashMap",
            "java.util.TreeMap",
            "java.util.NavigableMap",
            "java.util.SortedMap",
            "java.util.concurrent.ConcurrentHashMap",
            "java.util.concurrent.ConcurrentMap",
        )
    }
}
