package no.beint.riss.mcp;

import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.TreeSet;

/** A topic can have members in several contexts. Group operations before deduplicating names. */
final class TopicIndex {
    private final Map<String, Set<String>> names = new TreeMap<>();

    void add(List<String> scopes, List<String> topics) {
        for (var scope : scopes.isEmpty() ? List.of("all") : scopes) {
            names.computeIfAbsent(scope, _ -> new TreeSet<>()).addAll(topics);
        }
    }

    Map<String, List<String>> grouped() {
        var result = new TreeMap<String, List<String>>();
        names.forEach((scope, topics) -> result.put(scope, List.copyOf(topics)));
        return result;
    }
}
