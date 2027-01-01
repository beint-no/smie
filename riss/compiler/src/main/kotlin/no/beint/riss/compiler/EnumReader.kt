package no.beint.riss.compiler

import com.google.devtools.ksp.symbol.ClassKind
import com.google.devtools.ksp.symbol.KSClassDeclaration
import com.google.devtools.ksp.symbol.KSFile
import java.lang.classfile.ClassFile
import java.lang.classfile.Opcode
import java.lang.classfile.instruction.ConstantInstruction
import java.lang.classfile.instruction.FieldInstruction
import java.lang.classfile.instruction.InvokeInstruction
import java.net.URLClassLoader
import java.nio.file.Files
import java.nio.file.Path
import java.util.jar.JarFile

internal data class EnumEntryValues(
    val name: String,
    val values: Map<String, String>,
)

internal class EnumReader(
    private val classpath: List<Path>,
    private val diagnostics: Diagnostics,
) : AutoCloseable {
    private val entriesByClass = mutableMapOf<String, List<EnumEntryValues>>()
    private val lazyLoader = lazy {
        val urls = classpath.mapNotNull { path -> runCatching { path.toUri().toURL() }.getOrNull() }
        if (urls.isEmpty()) null else URLClassLoader(urls.toTypedArray(), ClassLoader.getPlatformClassLoader())
    }
    private val loader by lazyLoader

    override fun close() {
        if (lazyLoader.isInitialized()) loader?.close()
        entriesByClass.clear()
    }

    fun values(
        enumClass: KSClassDeclaration,
        property: String?,
        whereProperty: String?,
        whereValue: String?,
        location: String,
    ): List<String> {
        val entries = entriesByClass.getOrPut(enumClass.qualified()) {
            read(enumClass, location) ?: return emptyList()
        }
        val filtered = if (whereProperty.isNullOrBlank() || whereValue.isNullOrBlank()) {
            entries
        } else {
            entries.filter { it.values[whereProperty] == whereValue }
        }
        if (property.isNullOrBlank()) {
            return filtered.map { it.name }
        }
        val missing = filtered.filter { property !in it.values }
        if (missing.isNotEmpty()) {
            diagnostics.error(
                "RISS-ENUM",
                location,
                "enum ${enumClass.qualified()} is missing constructor value '$property' on ${missing.joinToString { it.name }}",
                enumClass,
            )
            return emptyList()
        }
        return filtered.map { it.values.getValue(property) }
    }

    private fun read(enumClass: KSClassDeclaration, location: String): List<EnumEntryValues>? {
        val fromSource = enumClass.containingFile?.let { readSource(enumClass, it) }
        if (!fromSource.isNullOrEmpty()) {
            return fromSource
        }
        val reflected = readReflectively(enumClass)
        if (!reflected.isNullOrEmpty()) {
            return reflected
        }
        val binary = enumClass.qualified().replace('.', '/') + ".class"
        val bytes = findClass(binary)
        if (bytes != null) {
            val parsed = readClass(enumClass, bytes)
            if (parsed != null) {
                return parsed
            }
        }
        val names = enumClass.declarations
            .filterIsInstance<KSClassDeclaration>()
            .filter { it.classKind == ClassKind.ENUM_ENTRY }
            .map { it.simpleName.asString() }
            .toList()
        if (names.isNotEmpty() && enumClass.containingFile != null) {
            return names.map { EnumEntryValues(it, emptyMap()) }
        }
        diagnostics.error(
            "RISS-ENUM",
            location,
            "cannot read compile-time values for enum ${enumClass.qualified()}",
            enumClass,
        )
        return null
    }

    private fun readSource(enumClass: KSClassDeclaration, file: KSFile): List<EnumEntryValues>? {
        val parameterNames = enumClass.primaryConstructor
            ?.parameters
            ?.mapNotNull { it.name?.asString() }
            .orEmpty()
        val source = runCatching { Files.readString(Path.of(file.filePath)) }.getOrNull() ?: return null
        val text = stripComments(source)
        val known = enumClass.declarations
            .filterIsInstance<KSClassDeclaration>()
            .filter { it.classKind == ClassKind.ENUM_ENTRY }
            .associateBy { it.simpleName.asString() }
        if (known.isEmpty()) {
            return null
        }
        val simple = enumClass.simpleName.asString()
        val bodies = findEnumBodies(text, simple)
        for (bodyStart in bodies) {
            val parsed = parseEnumBody(text, bodyStart + 1, known, parameterNames)
            if (parsed != null && parsed.size == known.size) {
                return parsed
            }
        }
        return null
    }

    private fun stripComments(source: String): String = buildString(source.length) {
        var i = 0
        while (i < source.length) {
            val c = source[i]
            when {
                c == '"' && source.startsWith("\"\"\"", i) -> {
                    val end = skipTripleQuoted(source, i)
                    append(source, i, end)
                    i = end
                }
                c == '"' || c == '\'' -> {
                    val end = skipQuoted(source, i)
                    append(source, i, end)
                    i = end
                }
                c == '/' && i + 1 < source.length && source[i + 1] == '/' -> {
                    append(' ')
                    val end = source.indexOf('\n', i + 2)
                    i = if (end < 0) source.length else end
                }
                c == '/' && i + 1 < source.length && source[i + 1] == '*' -> {
                    append(' ')
                    i += 2
                    var depth = 1
                    while (i < source.length && depth > 0) {
                        when {
                            source[i] == '/' && i + 1 < source.length && source[i + 1] == '*' -> { depth++; i += 2 }
                            source[i] == '*' && i + 1 < source.length && source[i + 1] == '/' -> { depth--; i += 2 }
                            else -> i++
                        }
                    }
                }
                else -> {
                    append(c)
                    i++
                }
            }
        }
    }

    private fun findEnumBodies(text: String, simpleName: String): List<Int> {
        val bodies = mutableListOf<Int>()
        var i = 0
        while (i < text.length) {
            val c = text[i]
            when {
                c == '"' && text.startsWith("\"\"\"", i) -> i = skipTripleQuoted(text, i)
                c == '"' || c == '\'' -> i = skipQuoted(text, i)
                c == '`' -> i = skipBackticked(text, i)
                c.isJavaIdentifierStart() -> {
                    val start = i
                    while (i < text.length && text[i].isJavaIdentifierPart()) i++
                    if (text.regionMatches(start, "enum", 0, 4) && i - start == 4) {
                        var pos = skipWhitespace(text, i)
                        val next = readIdentifier(text, pos)
                        if (next != null && next.first == "class") {
                            pos = skipWhitespace(text, next.second)
                        }
                        val name = readIdentifier(text, pos)
                        if (name != null && name.first == simpleName) {
                            val brace = findClassBodyStart(text, name.second)
                            if (brace >= 0) bodies += brace
                        }
                    }
                }
                else -> i++
            }
        }
        return bodies
    }

    private fun findClassBodyStart(text: String, start: Int): Int {
        var i = start
        var parenDepth = 0
        while (i < text.length) {
            val c = text[i]
            when {
                c == '"' && text.startsWith("\"\"\"", i) -> i = skipTripleQuoted(text, i)
                c == '"' || c == '\'' -> i = skipQuoted(text, i)
                c == '`' -> i = skipBackticked(text, i)
                c == '(' -> { parenDepth++; i++ }
                c == ')' && parenDepth > 0 -> { parenDepth--; i++ }
                c == '{' && parenDepth == 0 -> return i
                c == ';' && parenDepth == 0 -> return -1
                else -> i++
            }
        }
        return -1
    }

    private fun parseEnumBody(
        text: String,
        start: Int,
        known: Map<String, KSClassDeclaration>,
        parameterNames: List<String>,
    ): List<EnumEntryValues>? {
        val entries = mutableListOf<EnumEntryValues>()
        var i = start
        while (i < text.length) {
            i = skipWhitespace(text, i)
            if (i >= text.length || text[i] == ';' || text[i] == '}') break
            // Skip any annotations placed on the enum entry.
            while (i < text.length && text[i] == '@') {
                i++
                while (i < text.length && (text[i].isJavaIdentifierPart() || text[i] == '.' || text[i] == ':')) i++
                i = skipWhitespace(text, i)
                if (i < text.length && text[i] == '<') {
                    i = skipBalanced(text, i, '<', '>')
                    i = skipWhitespace(text, i)
                }
                if (i < text.length && text[i] == '(') {
                    i = skipBalanced(text, i, '(', ')')
                    i = skipWhitespace(text, i)
                }
            }
            if (i >= text.length || text[i] == ';' || text[i] == '}') break
            val ident = readIdentifier(text, i) ?: return null
            val name = ident.first
            i = skipWhitespace(text, ident.second)
            val args = if (i < text.length && text[i] == '(') {
                val (parsedArgs, afterClose) = arguments(text, i + 1)
                i = skipWhitespace(text, afterClose)
                parsedArgs
            } else {
                emptyList()
            }
            if (i < text.length && text[i] == '{') {
                i = skipBalanced(text, i, '{', '}')
                i = skipWhitespace(text, i)
            }
            if (i < text.length && text[i] == ',') {
                i++
            }
            val entry = known[name] ?: return null
            val values = linkedMapOf<String, String>()
            args.filter(String::isNotBlank).forEachIndexed { index, argument ->
                val named = NAMED_ARGUMENT_REGEX.matchEntire(argument.trim())
                val parameter = named?.groupValues?.get(1) ?: parameterNames.getOrNull(index) ?: return@forEachIndexed
                values[parameter] = decodeArgument(named?.groupValues?.get(2) ?: argument)
            }
            entry.annotation(Names.JSON_PROPERTY)?.string("value")?.let { values["value"] = it }
            entries += EnumEntryValues(name, values)
        }
        return entries
    }

    private fun skipWhitespace(text: String, start: Int): Int {
        var i = start
        while (i < text.length && text[i].isWhitespace()) i++
        return i
    }

    private fun readIdentifier(text: String, start: Int): Pair<String, Int>? {
        if (start >= text.length) return null
        if (text[start] == '`') {
            val end = text.indexOf('`', start + 1)
            return if (end < 0) null else text.substring(start + 1, end) to (end + 1)
        }
        if (!text[start].isJavaIdentifierStart()) return null
        var i = start + 1
        while (i < text.length && text[i].isJavaIdentifierPart()) i++
        return text.substring(start, i) to i
    }

    private fun skipQuoted(text: String, start: Int): Int {
        val quote = text[start]
        var i = start + 1
        while (i < text.length) {
            val c = text[i]
            if (c == '\\') {
                i += 2
            } else if (c == quote) {
                return i + 1
            } else {
                i++
            }
        }
        return text.length
    }

    private fun skipBackticked(text: String, start: Int): Int {
        val end = text.indexOf('`', start + 1)
        return if (end < 0) text.length else end + 1
    }

    private fun skipTripleQuoted(text: String, start: Int): Int {
        val close = text.indexOf("\"\"\"", start + 3)
        if (close < 0) return text.length
        var end = close + 3
        while (end < text.length && text[end] == '"') end++
        return end
    }

    private fun skipBalanced(text: String, start: Int, open: Char, close: Char): Int {
        var i = start + 1
        var depth = 1
        while (i < text.length && depth > 0) {
            val c = text[i]
            when {
                c == '"' && text.startsWith("\"\"\"", i) -> i = skipTripleQuoted(text, i)
                c == '"' || c == '\'' -> i = skipQuoted(text, i)
                c == '`' -> i = skipBackticked(text, i)
                c == open -> { depth++; i++ }
                c == close -> { depth--; i++ }
                else -> i++
            }
        }
        return i
    }

    /** Raw arguments from [start], just after the opening parenthesis, and the index just after its closing one. */
    private fun arguments(text: String, start: Int): Pair<List<String>, Int> {
        val values = mutableListOf<String>()
        var argument = start
        var depth = 0
        var index = start
        while (index < text.length) {
            val character = text[index]
            when {
                character == '"' && text.startsWith("\"\"\"", index) -> {
                    index = skipTripleQuoted(text, index)
                    continue
                }
                character == '"' || character == '\'' -> {
                    index = skipQuoted(text, index)
                    continue
                }
                character in "([{" -> depth++
                depth > 0 && character in ")]}" -> depth--
                depth == 0 && (character == ',' || character == ')') -> {
                    values += text.substring(argument, index)
                    if (character == ')') return values to (index + 1)
                    argument = index + 1
                }
            }
            index++
        }
        return values to index
    }

    private fun decodeArgument(raw: String): String {
        val trimmed = raw.trim()
        return when {
            trimmed.length >= 6 && trimmed.startsWith("\"\"\"") && trimmed.endsWith("\"\"\"") ->
                trimmed.substring(3, trimmed.length - 3)
            trimmed.length >= 2 && trimmed.startsWith('"') && trimmed.endsWith('"') ->
                unescapeString(trimmed.substring(1, trimmed.length - 1))
            trimmed.length >= 2 && trimmed.startsWith('\'') && trimmed.endsWith('\'') ->
                unescapeString(trimmed.substring(1, trimmed.length - 1))
            NUMERIC_LITERAL_REGEX.matches(trimmed) ->
                trimmed.replace("_", "").trimEnd('L', 'l', 'F', 'f', 'D', 'd').removePrefix("+")
            QUALIFIED_IDENT_REGEX.matches(trimmed) -> trimmed.substringAfterLast('.')
            else -> trimmed
        }
    }

    private fun unescapeString(raw: String): String {
        if ('\\' !in raw) return raw
        return buildString(raw.length) {
            var i = 0
            while (i < raw.length) {
                val c = raw[i]
                if (c == '\\' && i + 1 < raw.length) {
                    when (val next = raw[i + 1]) {
                        'n' -> { append('\n'); i += 2 }
                        'r' -> { append('\r'); i += 2 }
                        't' -> { append('\t'); i += 2 }
                        'b' -> { append('\b'); i += 2 }
                        'f' -> { append('\u000c'); i += 2 }
                        '"' -> { append('"'); i += 2 }
                        '\'' -> { append('\''); i += 2 }
                        '\\' -> { append('\\'); i += 2 }
                        '$' -> { append('$'); i += 2 }
                        'u' -> {
                            val hex = if (i + 6 <= raw.length) raw.substring(i + 2, i + 6).toIntOrNull(16) else null
                            if (hex != null) {
                                append(hex.toChar())
                                i += 6
                            } else {
                                append(c)
                                i++
                            }
                        }
                        else -> { append(next); i += 2 }
                    }
                } else {
                    append(c)
                    i++
                }
            }
        }
    }

    private fun readReflectively(enumClass: KSClassDeclaration): List<EnumEntryValues>? {
        val loader = loader ?: return null
        return try {
            val type = Class.forName(enumClass.qualified(), true, loader)
            val constants = type.enumConstants ?: return null
            val parameterNames = enumClass.primaryConstructor
                ?.parameters
                ?.mapNotNull { it.name?.asString() }
                .orEmpty()
            val methods = type.methods
            val accessors = parameterNames.mapNotNull { parameter ->
                val getterName = "get${parameter.replaceFirstChar(Char::uppercaseChar)}"
                val method = methods.firstOrNull { it.name == getterName && it.parameterCount == 0 }
                    ?: methods.firstOrNull { it.name == parameter && it.parameterCount == 0 }
                    ?: return@mapNotNull null
                parameter to method
            }
            constants.map { constant ->
                val values = linkedMapOf<String, String>()
                accessors.forEach { (parameter, method) ->
                    val raw = method.invoke(constant) ?: return@forEach
                    values[parameter] = when (raw) {
                        is Enum<*> -> raw.name
                        else -> raw.toString()
                    }
                }
                EnumEntryValues((constant as Enum<*>).name, values)
            }
        } catch (_: Throwable) {
            null
        }
    }

    private fun findClass(resource: String): ByteArray? {
        loader?.getResourceAsStream(resource)?.use { return it.readAllBytes() }
        classpath.forEach { root ->
            if (Files.isDirectory(root)) {
                val file = root.resolve(resource)
                if (Files.isRegularFile(file)) {
                    return Files.readAllBytes(file)
                }
            } else if (Files.isRegularFile(root) && root.fileName.toString().endsWith(".jar")) {
                JarFile(root.toFile()).use { jar ->
                    val entry = jar.getJarEntry(resource) ?: return@use
                    jar.getInputStream(entry).use { return it.readAllBytes() }
                }
            }
        }
        return null
    }

    private fun readClass(enumClass: KSClassDeclaration, bytes: ByteArray): List<EnumEntryValues>? {
        val parameterNames = enumClass.primaryConstructor
            ?.parameters
            ?.mapNotNull { it.name?.asString() }
            .orEmpty()
        if (parameterNames.isEmpty()) {
            return enumClass.declarations
                .filterIsInstance<KSClassDeclaration>()
                .filter { it.classKind == ClassKind.ENUM_ENTRY }
                .map { EnumEntryValues(it.simpleName.asString(), emptyMap()) }
                .toList()
                .takeIf { it.isNotEmpty() }
        }
        return readEnumEntries(enumClass.qualified().replace('.', '/'), parameterNames, bytes)
    }

    private companion object {
        val NAMED_ARGUMENT_REGEX = Regex("""(\w+)\s*=(?!=)(.*)""", RegexOption.DOT_MATCHES_ALL)
        val NUMERIC_LITERAL_REGEX = Regex("""[+-]?[0-9][0-9_]*(?:\.[0-9][0-9_]*)?(?:[eE][+-]?[0-9][0-9_]*)?[LlFfDd]?""")
        val QUALIFIED_IDENT_REGEX = Regex("""[A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)+""")
    }
}

internal fun readEnumEntries(
    owner: String,
    parameterNames: List<String>,
    bytes: ByteArray,
): List<EnumEntryValues>? {
    val entries = mutableListOf<EnumEntryValues>()
    val stack = mutableListOf<String>()
    val initializer = ClassFile.of().parse(bytes).methods()
        .firstOrNull { it.methodName().equalsString("<clinit>") }
        ?.code()
        ?.orElse(null)
        ?: return null

    initializer.forEach { element ->
        when (element) {
            is ConstantInstruction -> stack += when (element.opcode()) {
                Opcode.ACONST_NULL -> ""
                else -> element.constantValue().toString()
            }

            is FieldInstruction -> if (element.opcode() == Opcode.GETSTATIC) {
                stack += element.name().stringValue()
            }

            is InvokeInstruction -> {
                if (
                    element.opcode() == Opcode.INVOKESPECIAL &&
                    element.owner().asInternalName() == owner &&
                    element.name().equalsString("<init>")
                ) {
                    val declared = parameterNames.size
                    if (stack.size >= declared + 2) {
                        val args = stack.takeLast(declared)
                        val enumName = stack.getOrNull(stack.size - declared - 2).orEmpty()
                        val values = linkedMapOf<String, String>()
                        parameterNames.forEachIndexed { index, parameter ->
                            values[parameter] = args.getOrElse(index) { "" }
                        }
                        if (enumName.isNotBlank()) {
                            entries += EnumEntryValues(enumName, values)
                        }
                    }
                    stack.clear()
                } else if (element.opcode() != Opcode.INVOKESPECIAL) {
                    stack.clear()
                }
            }

            else -> Unit
        }
    }

    return entries.takeIf { it.isNotEmpty() }
}
