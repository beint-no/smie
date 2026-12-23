package smie.graphql;


import smie.graphql.GraphqlDocument.Field;
import smie.graphql.GraphqlDocument.Fragment;
import smie.graphql.GraphqlDocument.FragmentSpread;
import smie.graphql.GraphqlDocument.InlineFragment;
import smie.graphql.GraphqlDocument.Operation;
import smie.graphql.GraphqlDocument.Selection;
import smie.graphql.GraphqlDocument.TypeRef;
import smie.graphql.GraphqlDocument.Value;
import smie.graphql.GraphqlDocument.Variable;

import java.util.ArrayList;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;

/**
 * Checks GraphQL operations against a schema and writes Kotlin for them: one class per operation holding its
 * variables, request document and response model, plus the fragments, enums and input objects they use.
 * Response classes read themselves from Jackson trees, so no reflection or runtime library is involved.
 */
public final class GraphqlCodegen {
    private static final Set<String> KOTLIN_KEYWORDS = Set.of(
        "as", "break", "class", "continue", "do", "else", "false", "for", "fun", "if", "in", "interface", "is", "null",
        "object", "package", "return", "super", "this", "throw", "true", "try", "typealias", "typeof", "val", "var",
        "when", "while");
    private static final Map<String, String> BUILT_IN_SCALARS = Map.of(
        "String", "kotlin.String", "ID", "kotlin.String", "Int", "kotlin.Int", "Float", "kotlin.Double",
        "Boolean", "kotlin.Boolean");
    private static final Map<String, String> SCALAR_READERS = Map.of(
        "String", "string()", "ID", "string()", "Int", "int()", "Float", "double()", "Boolean", "boolean()");

    private final Map<String, Object> schema;
    private final Map<String, Operation> operations;
    private final Map<String, Fragment> fragments;
    private final String packageName;
    private final Set<String> usedFragments = new LinkedHashSet<>();
    private final Set<String> usedEnums = new LinkedHashSet<>();
    private final Set<String> usedInputs = new LinkedHashSet<>();
    private final Map<String, String> fragmentFiles = new TreeMap<>();
    /** Selection sets holding a fragment that only some types match; they also ask for {@code __typename}. */
    private final Set<List<Selection>> typenameSelections = java.util.Collections.newSetFromMap(new java.util.IdentityHashMap<>());
    private String source = "";
    /** Variables of the operation being generated; empty inside fragments, which use none here. */
    private Map<String, Variable> variables = Map.of();

    private record Property(String name, String type, String reader) {}

    private static final class Model {
        final String name;
        final List<Property> properties = new ArrayList<>();

        Model(String name) {
            this.name = name;
        }
    }

    /** Model classes of one operation or fragment; their names are unique within it. */
    private static final class Scope {
        final List<Model> models = new ArrayList<>();
        final Set<String> usedNames = new HashSet<>();

        String uniqueName(String name) {
            var unique = name;
            for (var suffix = 1; !usedNames.add(unique.toLowerCase(Locale.ROOT)); suffix++) {
                unique = name + suffix;
            }
            return unique;
        }
    }

    @SuppressWarnings("unchecked")
    public GraphqlCodegen(String schemaJson, Map<String, String> documents, String packageName) {
        this.schema = (Map<String, Object>) SmieJson.parse(schemaJson);
        this.operations = new TreeMap<>();
        this.fragments = new TreeMap<>();
        documents.forEach((name, text) -> GraphqlDocument.parse(text, name, operations, fragments));
        this.packageName = packageName;
    }

    /** Returns the generated sources by path relative to the source root. */
    public Map<String, String> generate() {
        var files = new TreeMap<String, String>();
        var directory = packageName.replace('.', '/') + "/";
        for (var operation : operations.values()) {
            source = operation.source() + " " + operation.name();
            var suffix = operation.kind().equals("query") ? "Query" : "Mutation";
            var className = operation.name().endsWith(suffix) ? operation.name() : operation.name() + suffix;
            files.put(directory + className + ".kt", operation(operation, className));
        }
        fragmentFiles.forEach((name, file) -> files.put(directory + "fragment/" + name + ".kt", withImports(file)));
        for (var name : fragments.keySet()) {
            if (!usedFragments.contains(name)) throw new IllegalArgumentException("Fragment " + name + " is never used");
        }
        for (var index = 0; index < usedInputs.size(); index++) {
            var name = List.copyOf(usedInputs).get(index);
            files.put(directory + "type/" + name + ".kt", withImports(input(name)));
        }
        for (var name : usedEnums) {
            files.put(directory + "type/" + name + ".kt", enumeration(name));
        }
        return files;
    }

    private String operation(Operation operation, String className) {
        var rootType = (String) schema.get(operation.kind().equals("query") ? "queryType" : "mutationType");
        var scope = new Scope();
        scope.usedNames.add(className.toLowerCase(Locale.ROOT));
        var declaredVariables = new LinkedHashMap<String, Variable>();
        for (var variable : operation.variables()) {
            if (declaredVariables.put(variable.name(), variable) != null) throw error("Duplicate variable $" + variable.name());
            inputType(variable.type());
            if (variable.defaultValue() != null) {
                variables = Map.of();
                checkValue(variable.defaultValue(), variable.type(), false, "default of $" + variable.name());
            }
        }
        variables = declaredVariables;
        var data = new Model(scope.uniqueName("Data"));
        scope.models.add(data);
        model(scope, data, rootType, operation.selections());
        variables = Map.of();

        var document = GraphqlDocument.print(operation, fragments, typenameSelections::contains);
        var declared = new LinkedHashSet<String>();
        var parameters = new ArrayList<String>();
        var variables = new ArrayList<String>();
        for (var variable : operation.variables()) {
            declared.add(variable.name());
            var optional = variable.defaultValue() != null;
            var type = optional ? variable.type().nullable() : variable.type();
            parameters.add("    public val " + identifier(variable.name()) + ": " + inputType(type) + (optional ? " = null" : "") + ",\n");
            var put = "put(" + quote(variable.name()) + ", " + inputWriter(identifier(variable.name()), type, 0) + ")";
            // A variable left out takes its default; one without a default is sent, null included.
            variables.add(optional ? "if (" + identifier(variable.name()) + " != null) " + put : put);
        }
        var used = GraphqlDocument.variablesIn(document.substring(document.indexOf('{')));
        if (!used.equals(declared)) {
            throw error("Variables declared " + declared + " but used " + used);
        }

        var out = header(packageName);
        out.append(parameters.isEmpty() ? "public class " : "public data class ").append(className).append("(\n");
        parameters.forEach(out::append);
        out.append(") : GraphqlOperation<").append(className).append(".Data> {\n");
        out.append("    override val document: kotlin.String get() = DOCUMENT\n\n");
        out.append("    override fun variables(): kotlin.collections.Map<kotlin.String, kotlin.Any?> = buildMap {\n");
        variables.forEach(variable -> out.append("        ").append(variable).append('\n'));
        out.append("    }\n\n");
        out.append("    override fun parse(data: JsonNode): Data = Data(data)\n");
        models(out, scope, "    ");
        out.append("\n    private companion object {\n        const val DOCUMENT = ").append(quote(document)).append("\n    }\n}\n");
        return out.toString();
    }

    /** The class of a fragment, generated on first use; fragments see no variables. */
    private String fragmentClass(String name) {
        var fragment = fragments.get(name);
        if (fragment == null) throw error("Unknown fragment " + name);
        if (usedFragments.add(name)) {
            var outerSource = source;
            var outerVariables = variables;
            source = fragment.source() + " " + name;
            variables = Map.of();
            fragmentFiles.put(name, fragment(fragment));
            source = outerSource;
            variables = outerVariables;
        }
        return packageName + ".fragment." + name;
    }

    private boolean alwaysMatches(String condition, String parentType) {
        var matching = possibleTypes(condition);
        if (matching.stream().noneMatch(possibleTypes(parentType)::contains)) {
            throw error("Fragment on " + condition + " can never match " + parentType);
        }
        return matching.containsAll(possibleTypes(parentType));
    }

    private String conditionOf(Selection selection) {
        return switch (selection) {
            case Field ignored -> null;
            case InlineFragment inline -> {
                requireType(inline.typeCondition());
                yield inline.typeCondition();
            }
            case FragmentSpread spread -> {
                if (!fragments.containsKey(spread.name())) throw error("Unknown fragment " + spread.name());
                yield fragments.get(spread.name()).typeCondition();
            }
        };
    }

    private String fragment(Fragment fragment) {
        var scope = new Scope();
        var root = new Model(scope.uniqueName(fragment.name()));
        requireType(fragment.typeCondition());
        model(scope, root, fragment.typeCondition(), fragment.selections());
        var out = header(packageName + ".fragment");
        out.append("public data class ").append(root.name).append("(\n");
        properties(out, root, "    ");
        out.append(") {\n");
        constructor(out, root, "    ");
        models(out, scope, "    ");
        out.append("}\n");
        return out.toString();
    }

    private void models(StringBuilder out, Scope scope, String indent) {
        for (var model : scope.models) {
            out.append('\n').append(indent).append("public data class ").append(model.name).append("(\n");
            properties(out, model, indent + "    ");
            out.append(indent).append(") {\n");
            constructor(out, model, indent + "    ");
            out.append(indent).append("}\n");
        }
    }

    private static void properties(StringBuilder out, Model model, String indent) {
        for (var property : model.properties) {
            out.append(indent).append("public val ").append(identifier(property.name)).append(": ").append(property.type).append(",\n");
        }
    }

    private static void constructor(StringBuilder out, Model model, String indent) {
        out.append(indent).append("internal constructor(json: JsonNode) : this(\n");
        for (var property : model.properties) {
            out.append(indent).append("    ").append(identifier(property.name)).append(" = ").append(property.reader).append(",\n");
        }
        out.append(indent).append(")\n");
    }

    private void model(Scope scope, Model model, String parentType, List<Selection> selections) {
        var names = new HashSet<String>();
        var needsTypename = false;
        for (var selection : selections) {
            var condition = conditionOf(selection);
            if (condition != null && !alwaysMatches(condition, parentType)) needsTypename = true;
        }
        if (needsTypename) {
            typenameSelections.add(selections);
            names.add("__typename");
            model.properties.add(new Property("__typename", "kotlin.String", "json.nonNull(\"__typename\").string()"));
        }
        for (var selection : selections) {
            if (!(selection instanceof Field field)) continue;
            var responseName = field.responseName();
            if (!names.add(responseName)) {
                if (responseName.equals("__typename")) continue;
                throw error("Field " + responseName + " is selected twice on " + parentType);
            }
            if (field.name().equals("__typename")) {
                model.properties.add(new Property(responseName, "kotlin.String", "json.nonNull(" + quote(responseName) + ").string()"));
                continue;
            }
            var definition = field(parentType, field.name());
            var location = parentType + "." + field.name();
            var given = new HashSet<String>();
            for (var argument : field.arguments()) {
                var declaration = definition.arguments().get(argument.name());
                if (declaration == null) throw error("Unknown argument " + argument.name() + " on " + location);
                if (!given.add(argument.name())) throw error("Duplicate argument " + argument.name() + " on " + location);
                var hasDefault = declaration.endsWith("=");
                checkValue(argument.value(), TypeRef.parse(hasDefault ? declaration.substring(0, declaration.length() - 1) : declaration),
                    hasDefault, location + "(" + argument.name() + ":)");
            }
            definition.arguments().forEach((name, type) -> {
                if (type.endsWith("!") && !given.contains(name)) throw error("Missing argument " + name + " on " + location);
            });
            var conditional = false;
            for (var directive : field.directives()) {
                if (!directive.name().equals("include") && !directive.name().equals("skip")) {
                    throw error("Unsupported directive @" + directive.name());
                }
                if (directive.arguments().size() != 1 || !directive.arguments().getFirst().name().equals("if")) {
                    throw error("@" + directive.name() + " takes exactly the argument if");
                }
                checkValue(directive.arguments().getFirst().value(), TypeRef.parse("Boolean!"), false, "@" + directive.name());
                conditional = true;
            }
            var type = conditional ? definition.type().nullable() : definition.type();
            var leaf = type.leaf();
            var kind = kind(leaf);
            String kotlinLeaf;
            String leafReader;
            if (kind.equals("SCALAR") || kind.equals("ENUM")) {
                if (!field.selections().isEmpty()) throw error(parentType + "." + field.name() + " has no fields to select");
                if (kind.equals("ENUM")) {
                    usedEnums.add(leaf);
                    kotlinLeaf = packageName + ".type." + leaf;
                    leafReader = null;
                } else {
                    kotlinLeaf = scalarType(leaf);
                    leafReader = SCALAR_READERS.getOrDefault(leaf, leaf.equals("JSON") ? "json()" : "text()");
                }
            } else {
                if (field.selections().isEmpty()) throw error(parentType + "." + field.name() + " needs a selection");
                if (field.selections().size() == 1 && field.selections().getFirst() instanceof FragmentSpread spread
                    && alwaysMatches(conditionOf(spread), leaf)) {
                    // A field that is nothing but one fragment is that fragment.
                    var node = "json." + (type.nonNull() ? "nonNull(" : "nullable(") + quote(responseName) + ")";
                    var fragmentClass = fragmentClass(spread.name());
                    model.properties.add(new Property(responseName, outputType(type, fragmentClass),
                        reader(node, type, fragmentClass, null, 0)));
                    continue;
                }
                var child = new Model(scope.uniqueName(capitalize(type.isList() ? singularize(responseName) : responseName)));
                scope.models.add(child);
                model(scope, child, leaf, field.selections());
                kotlinLeaf = child.name;
                leafReader = null;
            }
            var node = "json." + (type.nonNull() ? "nonNull(" : "nullable(") + quote(responseName) + ")";
            model.properties.add(new Property(responseName, outputType(type, kotlinLeaf),
                reader(node, type, kotlinLeaf, leafReader, 0)));
        }
        for (var selection : selections) {
            String propertyName;
            String className;
            String condition;
            switch (selection) {
                case Field ignored -> {
                    continue;
                }
                case FragmentSpread spread -> {
                    condition = conditionOf(spread);
                    propertyName = decapitalize(spread.name());
                    className = fragmentClass(spread.name());
                }
                case InlineFragment inline -> {
                    condition = conditionOf(inline);
                    var child = new Model(scope.uniqueName("On" + inline.typeCondition()));
                    scope.models.add(child);
                    model(scope, child, inline.typeCondition(), inline.selections());
                    propertyName = "on" + inline.typeCondition();
                    className = child.name;
                }
            }
            if (!names.add(propertyName)) throw error("Fragment " + propertyName + " is spread twice on " + parentType);
            if (alwaysMatches(condition, parentType)) {
                model.properties.add(new Property(propertyName, className, className + "(json)"));
            } else {
                var typeNames = possibleTypes(condition).stream().map(GraphqlCodegen::quote).toList();
                model.properties.add(new Property(propertyName, className + "?",
                    "if (json.nonNull(\"__typename\").string() in setOf(" + String.join(", ", typeNames) + ")) "
                        + className + "(json) else null"));
            }
        }
    }

    /** Checks that a literal or variable fits where it is used, the way the server would. */
    @SuppressWarnings("unchecked")
    private void checkValue(Value value, TypeRef expected, boolean locationHasDefault, String location) {
        switch (value.kind()) {
            case '$' -> {
                var variable = variables.get(value.text().substring(1));
                if (variable == null) throw error("Undeclared variable " + value.text() + " at " + location);
                var actual = variable.type();
                if (expected.nonNull() && !actual.nonNull() && (variable.defaultValue() != null || locationHasDefault)) {
                    actual = new TypeRef(actual.name(), actual.element(), true);
                }
                if (!fits(actual, expected)) {
                    throw error(value.text() + " of type " + variable.type() + " cannot be used as " + expected + " at " + location);
                }
            }
            case '[' -> {
                if (!expected.isList()) throw error("List given for " + expected + " at " + location);
                for (var item : value.items()) checkValue(item, expected.element(), false, location);
            }
            default -> {
                if (value.kind() == 'e' && value.text().equals("null")) {
                    if (expected.nonNull()) throw error("null given for " + expected + " at " + location);
                    return;
                }
                // A single value stands for a list of one.
                var name = expected.leaf();
                var kind = kind(name);
                var fits = switch (value.kind()) {
                    case '{' -> kind.equals("INPUT_OBJECT");
                    case 's' -> kind.equals("SCALAR") && !Set.of("Int", "Float", "Boolean").contains(name);
                    case 'n' -> kind.equals("SCALAR") && !Set.of("String", "Boolean").contains(name)
                        && (!name.equals("Int") || value.text().matches("-?\\d+"));
                    default -> value.text().equals("true") || value.text().equals("false")
                        ? name.equals("Boolean")
                        : kind.equals("ENUM") && ((List<String>) type(name).get("values")).contains(value.text());
                };
                if (!fits) throw error(value.text() + " is not a valid " + name + " at " + location);
                if (value.kind() == '{') {
                    var fields = (Map<String, String>) type(name).get("inputFields");
                    for (var index = 0; index < value.items().size(); index++) {
                        var field = value.names().get(index);
                        var declaration = fields.get(field);
                        if (declaration == null) throw error(name + " has no input field " + field + " at " + location);
                        var hasDefault = declaration.endsWith("=");
                        checkValue(value.items().get(index),
                            TypeRef.parse(hasDefault ? declaration.substring(0, declaration.length() - 1) : declaration),
                            hasDefault, location + "." + field);
                    }
                    fields.forEach((field, declaration) -> {
                        if (declaration.endsWith("!") && !value.names().contains(field)) {
                            throw error("Missing input field " + name + "." + field + " at " + location);
                        }
                    });
                }
            }
        }
    }

    private static boolean fits(TypeRef actual, TypeRef expected) {
        if (expected.nonNull() && !actual.nonNull()) return false;
        if (expected.isList() != actual.isList()) return false;
        return expected.isList() ? fits(actual.element(), expected.element()) : expected.name().equals(actual.name());
    }

    /** Kotlin that turns the Jackson node {@code node} into a value of {@code type}. */
    private static String reader(String node, TypeRef type, String kotlinLeaf, String leafReader, int depth) {
        var safe = type.nonNull() ? "." : "?.";
        if (type.isList()) {
            var element = "e" + depth;
            var elementNode = type.element().nonNull() ? element : element + ".orNull()";
            return node + safe + "elements { " + element + " -> "
                + reader(elementNode, type.element(), kotlinLeaf, leafReader, depth + 1) + " }";
        }
        if (leafReader != null) return node + safe + leafReader;
        if (kotlinLeaf.contains(".type.")) {
            return type.nonNull()
                ? kotlinLeaf + ".safeValueOf(" + node + ".string())"
                : node + "?.let { " + kotlinLeaf + ".safeValueOf(it.string()) }";
        }
        return type.nonNull() ? kotlinLeaf + "(" + node + ")" : node + "?.let { " + kotlinLeaf + "(it) }";
    }

    /** Shopify's custom scalars (dates, decimals, URLs) travel as JSON strings; only {@code JSON} is free-form. */
    private static String scalarType(String name) {
        return BUILT_IN_SCALARS.getOrDefault(name, name.equals("JSON") ? "kotlin.Any" : "kotlin.String");
    }

    private static String outputType(TypeRef type, String kotlinLeaf) {
        var kotlin = type.isList() ? "kotlin.collections.List<" + outputType(type.element(), kotlinLeaf) + ">" : kotlinLeaf;
        return type.nonNull() ? kotlin : kotlin + "?";
    }

    private String inputType(TypeRef type) {
        String kotlin;
        if (type.isList()) {
            kotlin = "kotlin.collections.List<" + inputType(type.element()) + ">";
        } else {
            kotlin = switch (kind(type.name())) {
                case "SCALAR" -> scalarType(type.name());
                case "ENUM" -> {
                    usedEnums.add(type.name());
                    yield packageName + ".type." + type.name();
                }
                case "INPUT_OBJECT" -> {
                    usedInputs.add(type.name());
                    yield packageName + ".type." + type.name();
                }
                default -> throw error(type.name() + " is not an input type");
            };
        }
        return type.nonNull() ? kotlin : kotlin + "?";
    }

    /** Kotlin that turns the variable or input field {@code value} into what Jackson writes as JSON. */
    private String inputWriter(String value, TypeRef type, int depth) {
        var safe = type.nonNull() ? "." : "?.";
        if (type.isList()) {
            var element = "e" + depth;
            var written = inputWriter(element, type.element(), depth + 1);
            return written.equals(element) ? value : value + safe + "map { " + element + " -> " + written + " }";
        }
        return switch (kind(type.name())) {
            case "ENUM" -> value + safe + "rawValue";
            case "INPUT_OBJECT" -> value + safe + "toJson()";
            default -> value;
        };
    }

    @SuppressWarnings("unchecked")
    private String input(String name) {
        source = "input " + name;
        var out = new StringBuilder("// Generated by build-logic from src/main/graphql. Do not edit.\npackage ")
            .append(packageName).append(".type\n\n").append(IMPORTS).append('\n');
        out.append("public data class ").append(name).append("(\n");
        var written = new ArrayList<String>();
        ((Map<String, String>) type(name).get("inputFields")).forEach((field, declaration) -> {
            var hasDefault = declaration.endsWith("=");
            var type = TypeRef.parse(hasDefault ? declaration.substring(0, declaration.length() - 1) : declaration);
            var required = type.nonNull() && !hasDefault;
            if (!required) type = type.nullable();
            out.append("    public val ").append(identifier(field)).append(": ").append(inputType(type))
                .append(required ? "" : " = null").append(",\n");
            written.add("        " + quote(field) + " to " + inputWriter(identifier(field), type, 0) + ",\n");
        });
        out.append(") {\n    internal fun toJson(): kotlin.collections.Map<kotlin.String, kotlin.Any?> = graphqlObject(\n");
        written.forEach(out::append);
        out.append("    )\n}\n");
        return out.toString();
    }

    @SuppressWarnings("unchecked")
    private String enumeration(String name) {
        var out = new StringBuilder("// Generated by build-logic from src/main/graphql. Do not edit.\npackage ")
            .append(packageName).append(".type\n\n");
        out.append("public enum class ").append(name).append("(public val rawValue: kotlin.String) {\n");
        for (var value : (List<String>) type(name).get("values")) {
            out.append("    ").append(identifier(value)).append("(").append(quote(value)).append("),\n");
        }
        out.append("\n    /** A value this build does not know: the schema gained it after generation. */\n");
        out.append("    UNKNOWN__(\"UNKNOWN__\"),\n    ;\n\n");
        out.append("    public companion object {\n");
        out.append("        private val byRawValue = entries.associateBy { it.rawValue }\n\n");
        out.append("        public fun safeValueOf(rawValue: kotlin.String): ").append(name)
            .append(" = byRawValue[rawValue] ?: UNKNOWN__\n    }\n}\n");
        return out.toString();
    }

    private static final String IMPORTS = "//imports\n";

    private StringBuilder header(String filePackage) {
        var out = new StringBuilder("// Generated by build-logic from src/main/graphql. Do not edit.\n");
        out.append("package ").append(filePackage).append("\n\n");
        return out.append(filePackage.equals(packageName) ? "" : IMPORTS).append("import tools.jackson.databind.JsonNode\n\n");
    }

    /** Files outside the root package import the runtime helpers they call. */
    private String withImports(String file) {
        var imports = new StringBuilder();
        for (var helper : List.of("boolean", "double", "elements", "graphqlObject", "int", "json", "nonNull", "nullable",
            "orNull", "string", "text")) {
            if (java.util.regex.Pattern.compile("(?<![A-Za-z])" + helper + "[ (]").matcher(file).find()) {
                imports.append("import ").append(packageName).append('.').append(helper).append('\n');
            }
        }
        return file.replace(IMPORTS, imports);
    }

    private record FieldDefinition(TypeRef type, Map<String, String> arguments) {}

    @SuppressWarnings("unchecked")
    private FieldDefinition field(String typeName, String fieldName) {
        var fields = (Map<String, Object>) type(typeName).get("fields");
        var definition = fields == null ? null : fields.get(fieldName);
        if (definition == null) throw error(typeName + " has no field " + fieldName);
        if (definition instanceof String type) return new FieldDefinition(TypeRef.parse(type), Map.of());
        var withArguments = (Map<String, Object>) definition;
        return new FieldDefinition(TypeRef.parse((String) withArguments.get("type")),
            new LinkedHashMap<>((Map<String, String>) withArguments.get("args")));
    }

    @SuppressWarnings("unchecked")
    private Map<String, Object> type(String name) {
        if (!(schema.get(name) instanceof Map<?, ?> type)) throw error("Unknown type " + name);
        return (Map<String, Object>) type;
    }

    private void requireType(String name) {
        var kind = kind(name);
        if (!kind.equals("OBJECT") && !kind.equals("INTERFACE") && !kind.equals("UNION")) {
            throw error(name + " cannot carry a fragment");
        }
    }

    private String kind(String typeName) {
        return (String) type(typeName).get("kind");
    }

    @SuppressWarnings("unchecked")
    private Set<String> possibleTypes(String typeName) {
        var possible = (List<String>) type(typeName).get("possibleTypes");
        return possible == null ? Set.of(typeName) : new LinkedHashSet<>(possible);
    }

    private IllegalArgumentException error(String message) {
        return new IllegalArgumentException(source + ": " + message);
    }

    private static String identifier(String name) {
        return KOTLIN_KEYWORDS.contains(name) ? "`" + name + "`" : name;
    }

    private static String capitalize(String name) {
        return name.substring(0, 1).toUpperCase(Locale.ROOT) + name.substring(1);
    }

    private static String decapitalize(String name) {
        return name.substring(0, 1).toLowerCase(Locale.ROOT) + name.substring(1);
    }

    private static String singularize(String name) {
        if (name.endsWith("ies") && name.length() > 3) return name.substring(0, name.length() - 3) + "y";
        if (name.endsWith("s") && name.length() > 1) return name.substring(0, name.length() - 1);
        return name;
    }

    /** A Kotlin string literal. */
    private static String quote(String value) {
        return GraphqlDocument.quote(value).replace("$", "\\$");
    }
}
