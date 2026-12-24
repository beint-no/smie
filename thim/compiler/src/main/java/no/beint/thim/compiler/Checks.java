package no.beint.thim.compiler;

import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

/**
 * Command-line entry point for build tools: {@code routes}, {@code messages}, {@code icons}, {@code css} or {@code ids},
 * then options as {@code --name value}, which may repeat. A failed check throws with a message for the developer.
 */
public final class Checks {
    private Checks() {}

    public static void main(String[] args) throws Exception {
        if (args.length % 2 == 0) throw new IllegalArgumentException("Expected a check and pairs of --option value");
        var options = new HashMap<String, List<String>>();
        for (int i = 1; i < args.length; i += 2) options.computeIfAbsent(args[i], ignored -> new ArrayList<>()).add(args[i + 1]);
        var jars = options.getOrDefault("--jar", List.of());
        var usages = options.getOrDefault("--usage", List.of());
        var modules = options.getOrDefault("--module", List.of());
        var failure = switch (args[0]) {
            case "routes" -> {
                ExternalRoutes.write(jars, one(options, "--output"));
                yield null;
            }
            case "messages" -> BuildChecks.verifyMessageUsage(jars);
            case "icons" -> BuildChecks.verifyIconUsage(jars);
            case "css" -> BuildChecks.verifyCssUsage(one(options, "--root"), options.getOrDefault("--css", List.of()), usages, modules);
            case "ids" -> BuildChecks.verifyIdReferences(one(options, "--root"), usages, modules);
            default -> throw new IllegalArgumentException("Unknown check " + args[0]);
        };
        if (failure != null) throw new IllegalStateException(failure);
    }

    private static String one(Map<String, List<String>> options, String name) {
        var values = options.getOrDefault(name, List.of());
        if (values.size() != 1) throw new IllegalArgumentException("Expected one " + name);
        return values.getFirst();
    }
}
