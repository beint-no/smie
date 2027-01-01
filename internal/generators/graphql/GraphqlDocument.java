package smie.graphql;

import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;

/** Parses the executable subset of GraphQL (operations and fragments) and prints it back in one line. */
final class GraphqlDocument {
    /** A type reference such as {@code [ID!]!}: a named type or a list, each nullable or not. */
    record TypeRef(String name, TypeRef element, boolean nonNull) {
        static TypeRef parse(String text) {
            var parser = new GraphqlDocument(text, "type");
            var type = parser.type();
            parser.expectEnd();
            return type;
        }

        boolean isList() {
            return element != null;
        }

        TypeRef nullable() {
            return new TypeRef(name, element, false);
        }

        /** The named type inside any list wrappers. */
        String leaf() {
            return element == null ? name : element.leaf();
        }

        @Override
        public String toString() {
            return (element == null ? name : "[" + element + "]") + (nonNull ? "!" : "");
        }
    }

    /**
     * A literal or variable. {@code kind} is {@code $} variable, {@code s} string, {@code n} number, {@code e} name
     * (enum value, boolean or null), {@code [} list or <code>{</code> object, whose {@code names} label its items.
     */
    record Value(char kind, String text, List<Value> items, List<String> names) {
        @Override
        public String toString() {
            return text;
        }
    }

    record Variable(String name, TypeRef type, Value defaultValue) {}

    record Argument(String name, Value value) {}

    record Directive(String name, List<Argument> arguments) {}

    sealed interface Selection permits Field, FragmentSpread, InlineFragment {}

    record Field(String alias, String name, List<Argument> arguments, List<Directive> directives,
                 List<Selection> selections) implements Selection {
        String responseName() {
            return alias == null ? name : alias;
        }
    }

    record FragmentSpread(String name) implements Selection {}

    record InlineFragment(String typeCondition, List<Selection> selections) implements Selection {}

    record Operation(String kind, String name, List<Variable> variables, List<Selection> selections, String source) {}

    record Fragment(String name, String typeCondition, List<Selection> selections, String source) {}

    private final String text;
    private final String source;
    private int position;
    private String token;
    private boolean tokenIsString;

    private GraphqlDocument(String text, String source) {
        this.text = text;
        this.source = source;
        advance();
    }

    static void parse(String text, String source, Map<String, Operation> operations, Map<String, Fragment> fragments) {
        var parser = new GraphqlDocument(text, source);
        while (parser.token != null) {
            if (parser.accept("fragment")) {
                var name = parser.name();
                parser.expect("on");
                var fragment = new Fragment(name, parser.name(), parser.selections(), source);
                if (fragments.put(name, fragment) != null) throw parser.error("Duplicate fragment " + name);
            } else {
                var kind = parser.name();
                if (!kind.equals("query") && !kind.equals("mutation")) throw parser.error("Unsupported definition " + kind);
                var name = parser.name();
                var variables = new ArrayList<Variable>();
                if (parser.accept("(")) {
                    while (!parser.accept(")")) {
                        parser.expect("$");
                        var variable = parser.name();
                        parser.expect(":");
                        var type = parser.type();
                        variables.add(new Variable(variable, type, parser.accept("=") ? parser.value() : null));
                    }
                }
                var operation = new Operation(kind, name, variables, parser.selections(), source);
                if (operations.put(name, operation) != null) throw parser.error("Duplicate operation " + name);
            }
        }
    }

    private List<Selection> selections() {
        expect("{");
        var selections = new ArrayList<Selection>();
        while (!accept("}")) {
            if (accept("...")) {
                if (accept("on")) {
                    selections.add(new InlineFragment(name(), selections()));
                } else {
                    selections.add(new FragmentSpread(name()));
                }
                continue;
            }
            var name = name();
            String alias = null;
            if (accept(":")) {
                alias = name;
                name = name();
            }
            var arguments = arguments();
            var directives = new ArrayList<Directive>();
            while (accept("@")) {
                directives.add(new Directive(name(), arguments()));
            }
            selections.add(new Field(alias, name, arguments, directives, "{".equals(token) ? selections() : List.of()));
        }
        if (selections.isEmpty()) throw error("Empty selection set");
        return selections;
    }

    private List<Argument> arguments() {
        var arguments = new ArrayList<Argument>();
        if (accept("(")) {
            while (!accept(")")) {
                var name = name();
                expect(":");
                arguments.add(new Argument(name, value()));
            }
        }
        return arguments;
    }

    private Value value() {
        if (accept("$")) {
            return new Value('$', "$" + name(), List.of(), List.of());
        }
        if (accept("[")) {
            var items = new ArrayList<Value>();
            while (!accept("]")) items.add(value());
            var text = "[" + String.join(", ", items.stream().map(Value::text).toList()) + "]";
            return new Value('[', text, items, List.of());
        }
        if (accept("{")) {
            var items = new ArrayList<Value>();
            var names = new ArrayList<String>();
            var fields = new ArrayList<String>();
            while (!accept("}")) {
                var name = name();
                expect(":");
                var item = value();
                if (names.contains(name)) throw error("Duplicate input field " + name);
                names.add(name);
                items.add(item);
                fields.add(name + ": " + item.text());
            }
            return new Value('{', "{" + String.join(", ", fields) + "}", items, names);
        }
        if (token == null || (!tokenIsString && "!():=@]}".contains(token))) throw error("Expected a value");
        Value value;
        if (tokenIsString) {
            value = new Value('s', quote(token), List.of(), List.of());
        } else {
            value = new Value(Character.isJavaIdentifierStart(token.charAt(0)) ? 'e' : 'n', token, List.of(), List.of());
        }
        advance();
        return value;
    }

    private TypeRef type() {
        TypeRef type;
        if (accept("[")) {
            var element = type();
            expect("]");
            type = new TypeRef(null, element, false);
        } else {
            type = new TypeRef(name(), null, false);
        }
        return accept("!") ? new TypeRef(type.name(), type.element(), true) : type;
    }

    private String name() {
        if (token == null || tokenIsString || !Character.isJavaIdentifierStart(token.charAt(0))) throw error("Expected a name");
        var name = token;
        advance();
        return name;
    }

    private boolean accept(String expected) {
        if (tokenIsString || !expected.equals(token)) return false;
        advance();
        return true;
    }

    private void expect(String expected) {
        if (!accept(expected)) throw error("Expected " + expected);
    }

    private void expectEnd() {
        if (token != null) throw error("Unexpected " + token);
    }

    private IllegalArgumentException error(String message) {
        var line = 1 + (int) text.substring(0, Math.min(position, text.length())).chars().filter(c -> c == '\n').count();
        return new IllegalArgumentException(source + ":" + line + ": " + message + (token == null ? "" : " near " + token));
    }

    private void advance() {
        tokenIsString = false;
        while (position < text.length()) {
            var c = text.charAt(position);
            if (c == '#') {
                while (position < text.length() && text.charAt(position) != '\n') position++;
            } else if (Character.isWhitespace(c) || c == ',' || c == 0xFEFF) {
                position++;
            } else {
                break;
            }
        }
        if (position >= text.length()) {
            token = null;
            return;
        }
        var start = position;
        var c = text.charAt(position);
        if (c == '"') {
            if (text.startsWith("\"\"\"", position)) throw error("Block strings are not supported");
            var value = new StringBuilder();
            position++;
            while (true) {
                if (position >= text.length() || text.charAt(position) == '\n') throw error("Unterminated string");
                var next = text.charAt(position++);
                if (next == '"') break;
                if (next != '\\') {
                    value.append(next);
                    continue;
                }
                var escaped = text.charAt(position++);
                switch (escaped) {
                    case 'n' -> value.append('\n');
                    case 't' -> value.append('\t');
                    case 'r' -> value.append('\r');
                    case 'b' -> value.append('\b');
                    case 'f' -> value.append('\f');
                    case 'u' -> {
                        value.append((char) Integer.parseInt(text.substring(position, position + 4), 16));
                        position += 4;
                    }
                    default -> value.append(escaped);
                }
            }
            token = value.toString();
            tokenIsString = true;
        } else if (text.startsWith("...", position)) {
            position += 3;
            token = "...";
        } else if ("!$():=@[]{}|&".indexOf(c) >= 0) {
            position++;
            token = String.valueOf(c);
        } else if (Character.isJavaIdentifierStart(c) && c != '$') {
            while (position < text.length() && Character.isJavaIdentifierPart(text.charAt(position))
                && text.charAt(position) != '$') position++;
            token = text.substring(start, position);
        } else if (c == '-' || Character.isDigit(c)) {
            position++;
            while (position < text.length() && "0123456789.eE+-".indexOf(text.charAt(position)) >= 0) position++;
            token = text.substring(start, position);
        } else {
            throw error("Unexpected character " + c);
        }
    }

    static String quote(String value) {
        var quoted = new StringBuilder("\"");
        for (var index = 0; index < value.length(); index++) {
            var c = value.charAt(index);
            switch (c) {
                case '"' -> quoted.append("\\\"");
                case '\\' -> quoted.append("\\\\");
                case '\n' -> quoted.append("\\n");
                case '\r' -> quoted.append("\\r");
                case '\t' -> quoted.append("\\t");
                default -> {
                    if (c < 0x20) quoted.append(String.format("\\u%04x", (int) c));
                    else quoted.append(c);
                }
            }
        }
        return quoted.append('"').toString();
    }

    /** Prints an operation with the fragments it uses, the way it is sent to the server. */
    static String print(Operation operation, Map<String, Fragment> fragments,
                        java.util.function.Predicate<List<Selection>> needsTypename) {
        var out = new StringBuilder(operation.kind()).append(' ').append(operation.name());
        if (!operation.variables().isEmpty()) {
            var variables = new ArrayList<String>();
            for (var variable : operation.variables()) {
                variables.add("$" + variable.name() + ": " + variable.type()
                    + (variable.defaultValue() == null ? "" : " = " + variable.defaultValue()));
            }
            out.append('(').append(String.join(", ", variables)).append(')');
        }
        var used = new LinkedHashMap<String, Fragment>();
        out.append(' ');
        print(operation.selections(), out, fragments, used, needsTypename);
        // Printing a fragment can pull in further fragments, so walk by index.
        for (var index = 0; index < used.size(); index++) {
            var fragment = List.copyOf(used.values()).get(index);
            out.append(" fragment ").append(fragment.name()).append(" on ").append(fragment.typeCondition()).append(' ');
            print(fragment.selections(), out, fragments, used, needsTypename);
        }
        return out.toString();
    }

    private static void print(List<Selection> selections, StringBuilder out, Map<String, Fragment> fragments,
                              Map<String, Fragment> used, java.util.function.Predicate<List<Selection>> needsTypename) {
        var parts = new ArrayList<String>();
        if (needsTypename.test(selections)
            && selections.stream().noneMatch(s -> s instanceof Field field && field.responseName().equals("__typename"))) {
            parts.add("__typename");
        }
        for (var selection : selections) {
            var part = new StringBuilder();
            switch (selection) {
                case Field field -> {
                    if (field.alias() != null) part.append(field.alias()).append(": ");
                    part.append(field.name()).append(print(field.arguments()));
                    for (var directive : field.directives()) {
                        part.append(" @").append(directive.name()).append(print(directive.arguments()));
                    }
                    if (!field.selections().isEmpty()) {
                        part.append(' ');
                        print(field.selections(), part, fragments, used, needsTypename);
                    }
                }
                case FragmentSpread spread -> {
                    var fragment = fragments.get(spread.name());
                    if (fragment == null) throw new IllegalArgumentException("Unknown fragment " + spread.name());
                    used.putIfAbsent(spread.name(), fragment);
                    part.append("...").append(spread.name());
                }
                case InlineFragment inline -> {
                    part.append("... on ").append(inline.typeCondition()).append(' ');
                    print(inline.selections(), part, fragments, used, needsTypename);
                }
            }
            parts.add(part.toString());
        }
        out.append("{ ").append(String.join(" ", parts)).append(" }");
    }

    private static String print(List<Argument> arguments) {
        if (arguments.isEmpty()) return "";
        var parts = new ArrayList<String>();
        for (var argument : arguments) parts.add(argument.name() + ": " + argument.value());
        return "(" + String.join(", ", parts) + ")";
    }

    /** Names of the variables an operation's own selections use, fragments excluded. */
    static Set<String> variablesIn(String printedDocument) {
        var names = new LinkedHashSet<String>();
        var matcher = java.util.regex.Pattern.compile("\\$([A-Za-z_][A-Za-z0-9_]*)").matcher(printedDocument);
        while (matcher.find()) names.add(matcher.group(1));
        return names;
    }
}
