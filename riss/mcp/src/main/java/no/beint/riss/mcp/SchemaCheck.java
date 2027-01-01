package no.beint.riss.mcp;

import java.math.BigDecimal;
import java.util.List;
import java.util.Map;

final class SchemaCheck {
    private static final int MAX_DEPTH = 96;
    private static final String[] COMBINATORS = {"allOf", "anyOf", "oneOf"};

    private SchemaCheck() {}

    /** Every anyOf branch that fails throws one, and callers only read the message, so skip the stack trace. */
    private static final class Mismatch extends IllegalArgumentException {
        Mismatch(String message) { super(message); }
        @Override public synchronized Throwable fillInStackTrace() { return this; }
    }

    private static final class State {
        final boolean output;
        final String[] keys = new String[MAX_DEPTH + 2];
        final int[] indices = new int[MAX_DEPTH + 2];
        int length;
        McpRuntime.SchemaDiagnostic diagnostic;

        State(boolean output) { this.output = output; }

        void pushProperty(String key) {
            keys[length] = key;
            length++;
        }

        void pushIndex(int index) {
            keys[length] = null;
            indices[length] = index;
            length++;
        }

        void pop() { length--; }

        String path() {
            var out = new StringBuilder(output ? length * 12 : 9 + length * 12);
            if (!output) out.append("arguments");
            for (int i = 0; i < length; i++) {
                var key = keys[i];
                if (key != null) {
                    if (output) out.append('/').append(pointer(key));
                    else out.append('.').append(key);
                } else {
                    if (output) out.append('/').append(indices[i]);
                    else out.append('[').append(indices[i]).append(']');
                }
            }
            return out.toString();
        }

        IllegalArgumentException fail(String suffix, String keyword, String expected, Object value) {
            var path = path();
            diagnostic = new McpRuntime.SchemaDiagnostic(path, keyword, expected, typeOf(value));
            return new Mismatch(path + suffix);
        }

        IllegalArgumentException failRequired(String key) {
            var path = path();
            var childPath = output ? path + "/" + pointer(key) : path + "." + key;
            diagnostic = new McpRuntime.SchemaDiagnostic(childPath, "required", "present", "missing");
            return new Mismatch(path + ": missing " + key);
        }
    }

    static McpRuntime.SchemaDiagnostic diagnostic(Object value, Map<String, Object> schema) {
        var state = new State(true);
        try { check(value, schema, defsOf(schema), 0, state); return null; }
        catch (IllegalArgumentException failure) {
            return state.diagnostic != null ? state.diagnostic
                    : new McpRuntime.SchemaDiagnostic("", "schema", "compiled_contract", "unknown");
        }
    }

    private static String typeOf(Object value) {
        if (value == null) return "null";
        if (value instanceof Map<?, ?>) return "object";
        if (value instanceof List<?>) return "array";
        if (value instanceof String) return "string";
        if (value instanceof Boolean) return "boolean";
        if (value instanceof Number) return isInteger(value) ? "integer" : "number";
        return "unknown";
    }

    private static String pointer(String key) {
        if (key.indexOf('~') < 0 && key.indexOf('/') < 0) return key;
        return key.replace("~", "~0").replace("/", "~1");
    }

    static void validate(Object value, Map<String, Object> schema) {
        check(value, schema, defsOf(schema), 0, new State(false));
    }

    private static Map<String, Object> defsOf(Map<String, Object> root) {
        return root.get("$defs") instanceof Map<?, ?> defs ? Json.object(defs) : null;
    }

    private static void check(Object value, Object schemaValue, Map<String, Object> defs, int depth, State state) {
        if (depth > MAX_DEPTH) throw state.fail(": schema nesting limit exceeded", "depth", "maximum_depth", value);
        if (Boolean.TRUE.equals(schemaValue)) return;
        if (Boolean.FALSE.equals(schemaValue)) throw state.fail(": value is not allowed", "false", "no_value", value);
        var schema = Json.object(schemaValue);
        var typeSpec = schema.get("type");
        if (schema.size() == 1 && typeSpec != null) {
            checkType(value, typeSpec, state);
            return;
        }
        if (schema.get("$ref") instanceof String ref) {
            if (!ref.startsWith("#/$defs/")) throw new IllegalArgumentException("Unsupported catalog schema reference");
            if (defs == null) throw new IllegalArgumentException("Expected a JSON object");
            var key = ref.indexOf('~', 8) < 0 ? ref.substring(8) : ref.substring(8).replace("~1", "/").replace("~0", "~");
            check(value, defs.get(key), defs, depth + 1, state);
        }
        for (var keyword : COMBINATORS) {
            if (!(schema.get(keyword) instanceof List<?> variants)) continue;
            int matches = 0;
            int savedLength = state.length;
            for (var variant : variants) {
                try { check(value, variant, defs, depth + 1, state); matches++; }
                catch (IllegalArgumentException failure) {
                    if (state.output && keyword.equals("allOf")) throw failure;
                    state.length = savedLength;
                }
            }
            if (keyword.equals("allOf") && matches != variants.size() || keyword.equals("anyOf") && matches == 0
                    || keyword.equals("oneOf") && matches != 1)
                throw state.fail(": does not satisfy " + keyword, keyword, "schema_constraint", value);
        }
        if (typeSpec != null) checkType(value, typeSpec, state);
        if (schema.get("enum") instanceof List<?> values) {
            boolean matchedEnum = false;
            for (var candidate : values) {
                if (equivalent(candidate, value)) { matchedEnum = true; break; }
            }
            if (!matchedEnum)
                throw state.fail(": value is outside the enum", "enum", "schema_constraint", value);
        }
        if (schema.containsKey("const") && !equivalent(schema.get("const"), value))
            throw state.fail(": unexpected constant", "const", "schema_constraint", value);
        if (value instanceof Map<?, ?>) {
            var object = Json.object(value);
            if (schema.get("required") instanceof List<?> requiredList) {
                for (var required : requiredList)
                    if (!object.containsKey(required)) throw state.failRequired(Json.string(required));
            } else if (schema.containsKey("required")) {
                Json.list(schema.get("required"));
            }
            var properties = Json.objectOrEmpty(schema.get("properties"));
            boolean hasAdditional = schema.containsKey("additionalProperties");
            var additional = hasAdditional ? schema.get("additionalProperties") : null;
            for (var entry : object.entrySet()) {
                var key = entry.getKey();
                var propSchema = properties.get(key);
                if (propSchema != null || properties.containsKey(key)) {
                    state.pushProperty(key);
                    check(entry.getValue(), propSchema, defs, depth + 1, state);
                    state.pop();
                } else if (hasAdditional) {
                    state.pushProperty(state.output ? "<additional-property>" : key);
                    check(entry.getValue(), additional, defs, depth + 1, state);
                    state.pop();
                }
            }
            size(object.size(), schema, "minProperties", "maxProperties", value, state);
        }
        if (value instanceof List<?> list) {
            size(list.size(), schema, "minItems", "maxItems", value, state);
            if (schema.containsKey("items")) {
                var itemSchema = schema.get("items");
                for (int i = 0; i < list.size(); i++) {
                    state.pushIndex(i);
                    check(list.get(i), itemSchema, defs, depth + 1, state);
                    state.pop();
                }
            }
        }
        if (value instanceof String string && (schema.get("minLength") instanceof Number || schema.get("maxLength") instanceof Number)) {
            size(string.codePointCount(0, string.length()), schema, "minLength", "maxLength", value, state);
        }
        if (value instanceof Number number) {
            var min = schema.get("minimum") instanceof Number n ? n : null;
            var max = schema.get("maximum") instanceof Number n ? n : null;
            var exMin = schema.get("exclusiveMinimum") instanceof Number n ? n : null;
            var exMax = schema.get("exclusiveMaximum") instanceof Number n ? n : null;
            if (min != null || max != null || exMin != null || exMax != null) {
                var decimal = decimal(number);
                if (min != null) bound(decimal, min, "minimum", -1, false, value, state);
                if (max != null) bound(decimal, max, "maximum", 1, false, value, state);
                if (exMin != null) bound(decimal, exMin, "exclusiveMinimum", -1, true, value, state);
                if (exMax != null) bound(decimal, exMax, "exclusiveMaximum", 1, true, value, state);
            }
        }
    }

    private static void checkType(Object value, Object typeSpec, State state) {
        if (typeSpec instanceof String type) {
            if (!matches(value, type)) throw state.fail(": expected " + type, "type", type, value);
        } else if (typeSpec instanceof List<?> types) {
            for (var type : types) {
                if (matches(value, Json.string(type))) return;
            }
            throw state.fail(": unexpected JSON type", "type", String.join("|", types.stream().map(Json::string).toList()), value);
        }
    }

    private static void bound(BigDecimal value, Number bound, String key, int invalidDirection, boolean exclusive, Object actual, State state) {
        int direction = value.compareTo(decimal(bound));
        if (direction == invalidDirection || exclusive && direction == 0) throw state.fail(": violates " + key, key, "schema_constraint", actual);
    }

    private static void size(int value, Map<String, Object> schema, String min, String max, Object actual, State state) {
        var minBound = schema.get(min) instanceof Number n ? n : null;
        var maxBound = schema.get(max) instanceof Number n ? n : null;
        if (minBound == null && maxBound == null) return;
        var decimal = BigDecimal.valueOf(value);
        if (minBound != null) bound(decimal, minBound, min, -1, false, actual, state);
        if (maxBound != null) bound(decimal, maxBound, max, 1, false, actual, state);
    }

    private static BigDecimal decimal(Number number) {
        return number instanceof BigDecimal value ? value : new BigDecimal(number.toString());
    }

    private static boolean equivalent(Object left, Object right) {
        if (left instanceof Number a && right instanceof Number b) return decimal(a).compareTo(decimal(b)) == 0;
        if (left instanceof List<?> a && right instanceof List<?> b) {
            if (a.size() != b.size()) return false;
            for (int i = 0; i < a.size(); i++) {
                if (!equivalent(a.get(i), b.get(i))) return false;
            }
            return true;
        }
        if (left instanceof Map<?, ?> a && right instanceof Map<?, ?> b) {
            if (a.size() != b.size()) return false;
            for (var entry : a.entrySet()) {
                var key = entry.getKey();
                if (!b.containsKey(key) || !equivalent(entry.getValue(), b.get(key))) return false;
            }
            return true;
        }
        return java.util.Objects.equals(left, right);
    }

    private static boolean isInteger(Object value) {
        if (value instanceof Integer || value instanceof Long || value instanceof Short || value instanceof Byte) return true;
        if (!(value instanceof Number number)) return false;
        var bd = decimal(number);
        return bd.scale() <= 0 || bd.stripTrailingZeros().scale() <= 0;
    }

    private static boolean matches(Object value, String type) {
        return switch (type) {
            case "null" -> value == null;
            case "object" -> value instanceof Map<?, ?>;
            case "array" -> value instanceof List<?>;
            case "string" -> value instanceof String;
            case "boolean" -> value instanceof Boolean;
            case "number" -> value instanceof Number;
            case "integer" -> isInteger(value);
            default -> throw new IllegalArgumentException("Unsupported schema type: " + type);
        };
    }
}
