import java.io.*;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.util.*;
import java.util.concurrent.ConcurrentHashMap;
import java.util.jar.JarFile;
import java.util.regex.Pattern;

/**
 * Pure JDK 27 implementation of all 4 Thim build-wide verification gates
 * (zero Gradle dependency, runs in-process inside SmieWorker):
 * 1. thim-message-usage  (ThimMessageUsageCheck)
 * 2. thim-icon-usage     (ThimIconUsageCheck)
 * 3. thim-css-usage      (ThimCssUsageCheck: !important, unused classes/#ids/--vars, unstyled HTML classes)
 * 4. thim-id-references  (ThimIdReferenceCheck: cross-template & JS #id references)
 */
public final class SmieThimChecks {

    private record Member(String owner, String name) {}
    private record ClassRefs(String className, Set<Member> methods, Set<Member> fields, Set<String> strings) {}

    private static ClassRefs readClassRefs(byte[] data, boolean incMethods, boolean incFields, boolean incStrings) throws IOException {
        try (var input = new DataInputStream(new ByteArrayInputStream(data))) {
            if (input.readInt() != 0xCAFEBABE) throw new IOException("Invalid class file");
            input.readUnsignedShort();
            input.readUnsignedShort();
            var count = input.readUnsignedShort();
            var tags = new byte[count];
            var utf8 = new String[count];
            var first = new int[count];
            var second = new int[count];
            for (var i = 1; i < count; i++) {
                var tag = input.readUnsignedByte();
                tags[i] = (byte) tag;
                switch (tag) {
                    case 1 -> utf8[i] = input.readUTF();
                    case 3, 4 -> input.readInt();
                    case 5, 6 -> { input.readLong(); i++; }
                    case 7, 8, 16, 19, 20 -> first[i] = input.readUnsignedShort();
                    case 9, 10, 11, 12, 17, 18 -> {
                        first[i] = input.readUnsignedShort();
                        second[i] = input.readUnsignedShort();
                    }
                    case 15 -> { input.readUnsignedByte(); input.readUnsignedShort(); }
                    default -> throw new IOException("Unsupported CP tag " + tag);
                }
            }
            input.readUnsignedShort();
            var thisClass = input.readUnsignedShort();
            var className = utf8[first[thisClass]];
            Set<Member> methods = incMethods ? new HashSet<>() : Set.of();
            Set<Member> fields = incFields ? new HashSet<>() : Set.of();
            Set<String> strings = incStrings ? new HashSet<>() : Set.of();
            for (var i = 1; i < count; i++) {
                var tag = tags[i];
                if (tag == 9 && incFields) {
                    var nat = second[i];
                    fields.add(new Member(utf8[first[first[i]]], utf8[first[nat]]));
                } else if ((tag == 10 || tag == 11) && incMethods) {
                    var nat = second[i];
                    methods.add(new Member(utf8[first[first[i]]], utf8[first[nat]]));
                } else if (tag == 1 && incStrings) {
                    strings.add(utf8[i]);
                }
            }
            return new ClassRefs(className, methods, fields, strings);
        }
    }

    // ===== 1. Thim Message Usage Check =====
    private static final String MSG_MANIFEST_DIR = "META-INF/thim/messages/";
    private record MsgIdentity(String catalogId, String key) {}
    private record MsgDef(String key, Member method, String reference) {}
    private record MsgManifest(String catalogId, boolean enforce, String apiClass, Set<MsgDef> definitions, Set<String> templateUsage) {}

    private static final class CatalogUsage {
        final String id;
        final Set<String> definitions = new LinkedHashSet<>();
        final Set<String> used = new LinkedHashSet<>();
        boolean enforce;
        Set<String> expectedDefinitions;
        CatalogUsage(String id) { this.id = id; }
        String add(MsgManifest m, String src) {
            var keys = new HashSet<String>();
            for (var d : m.definitions()) keys.add(d.key());
            if (expectedDefinitions != null && !expectedDefinitions.equals(keys)) {
                return "Modules compiled different definitions for shared Thim catalog " + id + " at " + src;
            }
            expectedDefinitions = keys;
            definitions.addAll(keys);
            used.addAll(m.templateUsage());
            enforce |= m.enforce();
            return null;
        }
    }

    public static String verifyMessageUsage(List<String> jarPaths) throws IOException {
        List<Map.Entry<String, String>> rawManifests = Collections.synchronizedList(new ArrayList<>());
        List<byte[]> allClasses = Collections.synchronizedList(new ArrayList<>());

        jarPaths.parallelStream().map(File::new).filter(File::isFile).forEach(f -> {
            try (var jar = new JarFile(f)) {
                var entries = jar.stream().filter(e -> !e.isDirectory()).toList();
                for (var e : entries) {
                    String name = e.getName();
                    if (name.endsWith(".class")) {
                        try (var in = jar.getInputStream(e)) { allClasses.add(in.readAllBytes()); }
                    } else if (name.startsWith(MSG_MANIFEST_DIR) && name.endsWith(".usage")) {
                        try (var in = jar.getInputStream(e)) {
                            rawManifests.add(Map.entry(f.getName() + "!" + name, new String(in.readAllBytes(), StandardCharsets.UTF_8)));
                        }
                    }
                }
            } catch (IOException ex) {
                throw new UncheckedIOException(ex);
            }
        });

        rawManifests.sort(Map.Entry.comparingByKey());
        if (rawManifests.isEmpty()) return null;

        var catalogs = new LinkedHashMap<String, CatalogUsage>();
        var methods = new HashMap<Member, List<MsgIdentity>>();
        var references = new HashMap<String, List<MsgIdentity>>();
        var generatedClasses = new HashSet<String>();

        for (var entry : rawManifests) {
            MsgManifest manifest = parseMsgManifest(entry.getValue(), entry.getKey());
            var catalog = catalogs.computeIfAbsent(manifest.catalogId(), CatalogUsage::new);
            String mismatch = catalog.add(manifest, entry.getKey());
            if (mismatch != null) return mismatch;
            generatedClasses.add(manifest.apiClass());
            for (var def : manifest.definitions()) {
                var id = new MsgIdentity(manifest.catalogId(), def.key());
                methods.computeIfAbsent(def.method(), ignored -> new ArrayList<>()).add(id);
                references.computeIfAbsent(def.reference(), ignored -> new ArrayList<>()).add(id);
            }
        }

        boolean hasEnforced = catalogs.values().stream().anyMatch(c -> c.enforce);
        if (hasEnforced) {
            Set<MsgIdentity> usedIds = ConcurrentHashMap.newKeySet();
            allClasses.parallelStream().forEach(bytes -> {
                try {
                    var refs = readClassRefs(bytes, true, false, true);
                    for (var gen : generatedClasses) {
                        if (refs.className().equals(gen) || refs.className().startsWith(gen + "$")) return;
                    }
                    for (var m : refs.methods()) {
                        var list = methods.get(m);
                        if (list != null) usedIds.addAll(list);
                    }
                    for (var s : refs.strings()) {
                        var list = references.get(s);
                        if (list != null) usedIds.addAll(list);
                    }
                } catch (IOException ignored) {}
            });
            for (var id : usedIds) {
                catalogs.get(id.catalogId()).used.add(id.key());
            }
        }

        var failures = new ArrayList<String>();
        for (var catalog : catalogs.values()) {
            if (!catalog.enforce) continue;
            var unused = new TreeSet<>(catalog.definitions);
            unused.removeAll(catalog.used);
            if (!unused.isEmpty()) failures.add("Unused messages in " + catalog.id + ": " + unused);
        }
        return failures.isEmpty() ? null : String.join("\n", failures);
    }

    private static MsgManifest parseMsgManifest(String text, String src) throws IOException {
        var lines = text.split("\\R");
        if (lines.length == 0 || !lines[0].equals("thim-message-usage\t1")) {
            throw new IOException("Unsupported Thim message usage manifest " + src);
        }
        String catalogId = null, apiClass = null;
        boolean enforce = false;
        var defs = new LinkedHashSet<MsgDef>();
        var tplUsage = new LinkedHashSet<String>();
        for (int i = 1; i < lines.length; i++) {
            var line = lines[i];
            if (line.isBlank()) continue;
            var f = line.split("\\t", -1);
            switch (f[0]) {
                case "catalog" -> catalogId = b64(f[1]);
                case "enforce" -> enforce = Boolean.parseBoolean(f[1]);
                case "api" -> apiClass = f[1];
                case "definition" -> defs.add(new MsgDef(b64(f[1]), new Member(f[2], f[3]), b64(f[4])));
                case "template" -> tplUsage.add(b64(f[1]));
                default -> throw new IOException("Unknown entry in Thim message manifest " + src + ": " + f[0]);
            }
        }
        if (catalogId == null || apiClass == null) throw new IOException("Incomplete Thim message manifest " + src);
        return new MsgManifest(catalogId, enforce, apiClass, defs, tplUsage);
    }

    private static String b64(String v) {
        return new String(Base64.getUrlDecoder().decode(v), StandardCharsets.UTF_8);
    }

    // ===== 2. Thim Icon Usage Check =====
    private static final String ICON_MANIFEST_DIR = "META-INF/thim/icons/";
    private record IconEntry(String name, String constant, boolean drawnByName) {}
    private record IconManifest(String enumClass, String generatedPackage, boolean runtime, List<IconEntry> icons) {
        boolean owns(String cls) {
            return cls.equals(enumClass) || cls.startsWith(enumClass + "$") || cls.startsWith(generatedPackage + "/");
        }
    }

    public static String verifyIconUsage(List<String> jarPaths) throws IOException {
        List<Map.Entry<String, String>> rawManifests = Collections.synchronizedList(new ArrayList<>());
        List<byte[]> allClasses = Collections.synchronizedList(new ArrayList<>());

        jarPaths.parallelStream().map(File::new).filter(File::isFile).forEach(f -> {
            try (var jar = new JarFile(f)) {
                var entries = jar.stream().filter(e -> !e.isDirectory()).toList();
                for (var e : entries) {
                    String name = e.getName();
                    if (name.endsWith(".class")) {
                        try (var in = jar.getInputStream(e)) { allClasses.add(in.readAllBytes()); }
                    } else if (name.startsWith(ICON_MANIFEST_DIR) && name.endsWith(".usage")) {
                        try (var in = jar.getInputStream(e)) {
                            rawManifests.add(Map.entry(f.getName() + "!" + name, new String(in.readAllBytes(), StandardCharsets.UTF_8)));
                        }
                    }
                }
            } catch (IOException ex) {
                throw new UncheckedIOException(ex);
            }
        });

        rawManifests.sort(Map.Entry.comparingByKey());
        if (rawManifests.isEmpty()) return null;

        List<IconManifest> manifests = new ArrayList<>();
        for (var e : rawManifests) manifests.add(parseIconManifest(e.getValue(), e.getKey()));

        Set<Member> chosen = ConcurrentHashMap.newKeySet();
        boolean needsScan = manifests.stream().anyMatch(m -> m.runtime() && m.icons().stream().anyMatch(ic -> !ic.drawnByName()));
        if (needsScan) {
            allClasses.parallelStream().forEach(bytes -> {
                try {
                    var refs = readClassRefs(bytes, false, true, false);
                    for (var m : manifests) if (m.owns(refs.className())) return;
                    chosen.addAll(refs.fields());
                } catch (IOException ignored) {}
            });
        }

        List<String> failures = new ArrayList<>();
        for (var m : manifests) {
            var unused = m.icons().stream()
                    .filter(ic -> !ic.drawnByName() && !(m.runtime() && chosen.contains(new Member(m.enumClass(), ic.constant()))))
                    .map(IconEntry::name)
                    .toList();
            if (!unused.isEmpty()) {
                failures.add("THIM-ICON-UNUSED " + m.enumClass().replace('/', '.') + ": no template draws " + unused
                        + " with <ui:icon-NAME/> and no code chooses them; delete their templates/icons/NAME.svg");
            }
        }
        return failures.isEmpty() ? null : String.join("\n", failures);
    }

    private static IconManifest parseIconManifest(String text, String src) throws IOException {
        var lines = text.split("\\R");
        if (lines.length == 0 || !lines[0].equals("thim-icon-usage\t1")) {
            throw new IOException("Unsupported Thim icon usage manifest " + src);
        }
        String enumClass = null, genPkg = null;
        boolean runtime = false;
        var icons = new ArrayList<IconEntry>();
        for (int i = 1; i < lines.length; i++) {
            var line = lines[i];
            if (line.isBlank()) continue;
            var f = line.split("\t", -1);
            switch (f[0]) {
                case "enum" -> enumClass = f[1];
                case "generated" -> genPkg = f[1];
                case "runtime" -> runtime = Boolean.parseBoolean(f[1]);
                case "icon" -> icons.add(new IconEntry(f[1], f[2], Boolean.parseBoolean(f[3])));
                default -> throw new IOException("Unknown entry in Thim icon manifest " + src + ": " + f[0]);
            }
        }
        if (enumClass == null || genPkg == null) throw new IOException("Incomplete Thim icon manifest " + src);
        return new IconManifest(enumClass, genPkg, runtime, icons);
    }

    // ===== Shared HTML Tag Scanner =====
    private record HtmlAttr(String value, int line) {}
    private record OpeningTag(String name, int line, Map<String, HtmlAttr> attributes) {}
    private record ScriptBlock(String body, int startLine) {}
    private record ScanResult(List<OpeningTag> tags, List<ScriptBlock> scripts) {}

    private static ScanResult scanHtml(String html) {
        var tags = new ArrayList<OpeningTag>();
        var scripts = new ArrayList<ScriptBlock>();
        var length = html.length();
        var index = 0;
        var line = 1;
        while (index < length) {
            var ch = html.charAt(index);
            if (ch == '\n') { line++; index++; continue; }
            if (ch != '<') { index++; continue; }
            if (html.startsWith("<!--", index)) {
                var end = html.indexOf("-->", index + 4);
                var next = end < 0 ? length : end + 3;
                line += countNewlines(html, index, next);
                index = next;
                continue;
            }
            if (index + 1 >= length) break;
            var nextChar = html.charAt(index + 1);
            if (nextChar == '/' || nextChar == '!' || nextChar == '?') {
                var end = findTagEnd(html, index + 2);
                var next = end < 0 ? length : end + 1;
                line += countNewlines(html, index, next);
                index = next;
                continue;
            }
            if (!Character.isLetter(nextChar)) { index++; continue; }

            var tagLine = line;
            var tagEnd = findTagEnd(html, index + 1);
            if (tagEnd < 0) break;

            var tag = parseOpeningTag(html, index + 1, tagEnd, tagLine);
            if (tag != null) tags.add(tag);
            var selfClosing = isSelfClosing(html, index + 1, tagEnd);
            line += countNewlines(html, index, tagEnd + 1);
            index = tagEnd + 1;

            if (tag != null && !selfClosing && (tag.name().equals("script") || tag.name().equals("style"))) {
                var bodyStart = index;
                var bodyLine = line;
                var closeStart = findClosingRawTag(html, index, tag.name());
                var bodyEnd = closeStart < 0 ? length : closeStart;
                if (tag.name().equals("script") && bodyEnd > bodyStart) {
                    scripts.add(new ScriptBlock(html.substring(bodyStart, bodyEnd), bodyLine));
                }
                if (closeStart < 0) {
                    line += countNewlines(html, bodyStart, length);
                    index = length;
                } else {
                    var closeEnd = html.indexOf('>', closeStart + 2);
                    var next = closeEnd < 0 ? length : closeEnd + 1;
                    line += countNewlines(html, bodyStart, next);
                    index = next;
                }
            }
        }
        return new ScanResult(tags, scripts);
    }

    private static OpeningTag parseOpeningTag(String html, int start, int end, int startLine) {
        var pos = start;
        var line = startLine;
        while (pos < end && Character.isWhitespace(html.charAt(pos))) {
            if (html.charAt(pos) == '\n') line++;
            pos++;
        }
        var nameStart = pos;
        while (pos < end) {
            var ch = html.charAt(pos);
            if (Character.isWhitespace(ch) || ch == '/') break;
            pos++;
        }
        if (pos == nameStart) return null;
        var tagName = html.substring(nameStart, pos).toLowerCase(Locale.ROOT);
        var attributes = new LinkedHashMap<String, HtmlAttr>();
        while (pos < end) {
            while (pos < end && (Character.isWhitespace(html.charAt(pos)) || html.charAt(pos) == '/')) {
                if (html.charAt(pos) == '\n') line++;
                pos++;
            }
            if (pos >= end) break;
            var attrLine = line;
            var attrStart = pos;
            while (pos < end) {
                var ch = html.charAt(pos);
                if (Character.isWhitespace(ch) || ch == '=' || ch == '/') break;
                pos++;
            }
            if (pos == attrStart) { pos++; continue; }
            var attrName = html.substring(attrStart, pos).toLowerCase(Locale.ROOT);
            while (pos < end && Character.isWhitespace(html.charAt(pos))) {
                if (html.charAt(pos) == '\n') line++;
                pos++;
            }
            String value = null;
            if (pos < end && html.charAt(pos) == '=') {
                pos++;
                while (pos < end && Character.isWhitespace(html.charAt(pos))) {
                    if (html.charAt(pos) == '\n') line++;
                    pos++;
                }
                if (pos < end && (html.charAt(pos) == '"' || html.charAt(pos) == '\'')) {
                    var quote = html.charAt(pos++);
                    var valueStart = pos;
                    while (pos < end && html.charAt(pos) != quote) {
                        if (html.charAt(pos) == '\n') line++;
                        pos++;
                    }
                    value = html.substring(valueStart, pos);
                    if (pos < end) pos++;
                } else {
                    var valueStart = pos;
                    while (pos < end && !Character.isWhitespace(html.charAt(pos))) pos++;
                    value = html.substring(valueStart, pos);
                }
            }
            attributes.putIfAbsent(attrName, new HtmlAttr(value, attrLine));
        }
        return new OpeningTag(tagName, startLine, attributes);
    }

    private static int findTagEnd(String html, int start) {
        char quote = 0;
        for (var i = start; i < html.length(); i++) {
            var ch = html.charAt(i);
            if (quote == 0) {
                if (ch == '"' || ch == '\'') quote = ch;
                else if (ch == '>') return i;
            } else if (ch == quote) quote = 0;
        }
        return -1;
    }

    private static boolean isSelfClosing(String html, int start, int end) {
        var i = end - 1;
        while (i >= start && Character.isWhitespace(html.charAt(i))) i--;
        return i >= start && html.charAt(i) == '/';
    }

    private static int findClosingRawTag(String html, int start, String tagName) {
        var needle = "</" + tagName;
        var length = html.length();
        var pos = start;
        while (pos < length) {
            var idx = indexOfIgnoreCase(html, needle, pos);
            if (idx < 0) return -1;
            var after = idx + needle.length();
            if (after >= length || Character.isWhitespace(html.charAt(after)) || html.charAt(after) == '>') return idx;
            pos = after;
        }
        return -1;
    }

    private static int indexOfIgnoreCase(String haystack, String needle, int fromIndex) {
        var limit = haystack.length() - needle.length();
        for (var i = fromIndex; i <= limit; i++) {
            if (haystack.regionMatches(true, i, needle, 0, needle.length())) return i;
        }
        return -1;
    }

    private static int countNewlines(String text, int start, int end) {
        var count = 0;
        for (var i = start; i < end; i++) if (text.charAt(i) == '\n') count++;
        return count;
    }

    // ===== Module Manifest Model (passed from Go as tab-delimited specs) =====
    private static final Pattern WHITESPACE = Pattern.compile("\\s+");
    private static final List<String> DEFAULT_IGNORED_VAR_PREFIXES = List.of("--wa-", "--sl-", "--adyen-", "--tw-", "--bs-");
    private static final Set<String> USAGE_EXTENSIONS = Set.of("html", "htm", "java", "kt", "kts", "js", "jsx", "mjs", "cjs", "ts", "tsx");
    private static final Set<String> HTML_EXTENSIONS = Set.of("html", "htm");
    private static final Set<String> JS_EXTENSIONS = Set.of("js", "jsx", "mjs", "cjs", "ts", "tsx");
    private static final Set<String> JVM_EXTENSIONS = Set.of("kt", "kts", "java");
    private static final Set<String> DECLARATION_ONLY_AT_RULES = Set.of(
            "@font-face", "@page", "@counter-style", "@font-palette-values", "@position-try", "@view-transition"
    );

    private record TemplateClassUse(String className, String file, int line) {}

    private record ModuleManifest(
            String modulePath,
            String moduleDir,
            boolean failOnUnusedCss,
            boolean failOnUnusedCssVariables,
            boolean failOnUnstyledCss,
            boolean failOnBrokenIdReferences,
            Set<String> runtimeCssClasses,
            Set<String> runtimeIds,
            Set<String> ignoredVarPrefixes,
            Set<String> checkedClassPrefixes,
            Set<String> localCssFiles,
            Set<String> localCssClasses,
            Set<String> externalCssClasses,
            Set<String> externalCssVarRefs,
            Set<String> externalCssVarPrefixes,
            List<TemplateClassUse> templateClasses
    ) {
        boolean owns(String rel) {
            if (moduleDir.isEmpty()) return true;
            return rel.equals(moduleDir) || rel.startsWith(moduleDir + "/");
        }
    }

    /**
     * Parses tab-delimited module spec:
     * 0:moduleId 1:relDir 2:failUnusedCss 3:failUnusedVars 4:failUnstyled 5:failBrokenIds
     * 6:runtimeClasses(,) 7:runtimeIds(,) 8:ignoredVarPrefixes(,) 9:checkedClassPrefixes(,)
     * 10:localCssAbsPaths(|) 11:externalCssAbsPaths(|) 12:templateAbsPaths(|)
     */
    private static List<ModuleManifest> buildManifests(Path root, List<String> specs) throws IOException {
        List<ModuleManifest> out = new ArrayList<>(specs.size());
        for (String spec : specs) {
            String[] p = spec.split("\t", -1);
            String modPath = ":" + p[0];
            String modDir = p[1].equals(".") ? "" : p[1];
            boolean failUnusedCss = Boolean.parseBoolean(p[2]);
            boolean failUnusedVars = Boolean.parseBoolean(p[3]);
            boolean failUnstyled = Boolean.parseBoolean(p[4]);
            boolean failBrokenIds = Boolean.parseBoolean(p[5]);
            Set<String> rtClasses = splitSet(p[6], ",");
            Set<String> rtIds = splitSet(p[7], ",");
            Set<String> ignoredVars = splitSet(p[8], ",");
            Set<String> checkedPrefixes = splitSet(p[9], ",");
            List<String> localCssPaths = splitList(p[10], "|");
            List<String> extCssPaths = splitList(p[11], "|");
            List<String> tplPaths = splitList(p[12], "|");

            boolean checkReverse = failUnstyled || !checkedPrefixes.isEmpty();
            Set<String> localCssRel = new TreeSet<>();
            Set<String> localCssClasses = new TreeSet<>();
            for (String cp : localCssPaths) {
                Path path = Paths.get(cp);
                if (!Files.isRegularFile(path) || ignoredCssPath(path)) continue;
                localCssRel.add(relativePath(root, path));
                if (checkReverse) {
                    var parsed = parseCss(Files.readString(path, StandardCharsets.UTF_8));
                    localCssClasses.addAll(parsed.classes());
                }
            }

            Set<String> extClasses = new TreeSet<>();
            Set<String> extVarRefs = new TreeSet<>();
            Set<String> extVarPrefixes = new TreeSet<>();
            for (String ep : extCssPaths) {
                Path path = Paths.get(ep);
                if (!Files.isRegularFile(path)) continue;
                var parsed = parseCss(Files.readString(path, StandardCharsets.UTF_8));
                if (checkReverse) extClasses.addAll(parsed.classes());
                extVarRefs.addAll(parsed.varRefs());
                extVarPrefixes.addAll(parsed.varPrefixes());
            }

            List<TemplateClassUse> tplClasses = new ArrayList<>();
            if (checkReverse) {
                for (String tp : tplPaths) {
                    Path path = Paths.get(tp);
                    if (!Files.isRegularFile(path)) continue;
                    String rel = relativePath(root, path);
                    var scan = scanHtml(Files.readString(path, StandardCharsets.UTF_8));
                    for (var tag : scan.tags()) {
                        if (tag.attributes().containsKey("th:class")) continue;
                        var ca = tag.attributes().get("class");
                        if (ca == null || ca.value() == null) continue;
                        for (var tok : WHITESPACE.split(ca.value())) {
                            if (tok.isEmpty() || isDynamicExpr(tok)) continue;
                            tplClasses.add(new TemplateClassUse(tok, rel, ca.line()));
                        }
                    }
                }
            }

            out.add(new ModuleManifest(
                    modPath, modDir, failUnusedCss, failUnusedVars, failUnstyled, failBrokenIds,
                    rtClasses, rtIds, ignoredVars, checkedPrefixes,
                    localCssRel, localCssClasses, extClasses, extVarRefs, extVarPrefixes, tplClasses
            ));
        }
        return out;
    }

    private static ModuleManifest findOwner(String rel, List<ModuleManifest> manifests) {
        ModuleManifest best = null;
        for (var m : manifests) {
            if (m.localCssFiles().contains(rel)) return m;
            if (m.owns(rel)) {
                if (best == null || m.moduleDir().length() > best.moduleDir().length()) best = m;
            }
        }
        return best;
    }

    // ===== 3. Thim CSS Usage Check =====
    public static String verifyCssUsage(String rootDir, List<String> cssAbsPaths, List<String> usageAbsPaths, List<String> moduleSpecs) throws IOException {
        Path root = Paths.get(rootDir).toAbsolutePath().normalize();
        List<ModuleManifest> manifests = buildManifests(root, moduleSpecs);
        List<Path> cssFiles = cssAbsPaths.stream().map(Paths::get)
                .filter(p -> Files.isRegularFile(p) && !ignoredCssPath(p))
                .sorted(Comparator.comparing(Path::toAbsolutePath))
                .distinct().toList();
        boolean hasReverse = manifests.stream().anyMatch(m -> m.failOnUnstyledCss() || !m.checkedClassPrefixes().isEmpty());
        if (cssFiles.isEmpty() && !hasReverse) return null;

        var classDefs = new TreeMap<String, Set<String>>();
        var idDefs = new TreeMap<String, Set<String>>();
        var enforcedVarDefs = new TreeMap<String, Set<String>>();
        var cssVarRefs = new LinkedHashSet<String>();
        var cssVarPrefixes = new LinkedHashSet<String>();
        var importantDecls = new ArrayList<String>();

        for (Path file : cssFiles) {
            String rel = relativePath(root, file);
            String src = Files.readString(file, StandardCharsets.UTF_8);
            for (int ln : importantLines(src)) importantDecls.add(rel + ":" + ln);
            var parsed = parseCss(src);
            for (var name : parsed.classes()) classDefs.computeIfAbsent(name, ignored -> new TreeSet<>()).add(rel);
            for (var id : parsed.ids()) idDefs.computeIfAbsent(id, ignored -> new TreeSet<>()).add(rel);
            cssVarRefs.addAll(parsed.varRefs());
            cssVarPrefixes.addAll(parsed.varPrefixes());

            var owner = findOwner(rel, manifests);
            boolean checkVars = owner == null || owner.failOnUnusedCssVariables();
            Collection<String> ignoredPrefixes = owner != null ? owner.ignoredVarPrefixes() : DEFAULT_IGNORED_VAR_PREFIXES;
            for (var v : parsed.variables()) {
                if (matchesAnyPrefix(v, ignoredPrefixes)) continue;
                if (checkVars) enforcedVarDefs.computeIfAbsent(v, ignored -> new TreeSet<>()).add(rel);
            }
        }

        for (var m : manifests) {
            cssVarRefs.addAll(m.externalCssVarRefs());
            cssVarPrefixes.addAll(m.externalCssVarPrefixes());
        }

        var usage = scanUsageFiles(usageAbsPaths);
        var allRuntimeClasses = new HashSet<String>();
        var exactClasses = new HashSet<>(usage.tokens());
        var exactIds = new HashSet<>(usage.idTokens());
        exactIds.addAll(usage.tokens());
        for (var m : manifests) {
            exactClasses.addAll(m.runtimeCssClasses());
            allRuntimeClasses.addAll(m.runtimeCssClasses());
            exactIds.addAll(m.runtimeIds());
        }

        var unusedClasses = new TreeSet<String>();
        for (var name : classDefs.keySet()) {
            if (!exactClasses.contains(name) && usage.prefixes().stream().noneMatch(name::startsWith)) {
                unusedClasses.add(name);
            }
        }

        var unusedIds = new TreeSet<String>();
        for (var id : idDefs.keySet()) {
            if (!exactIds.contains(id) && usage.idPrefixes().stream().noneMatch(id::startsWith)
                    && usage.prefixes().stream().noneMatch(id::startsWith)) {
                unusedIds.add(id);
            }
        }

        var allVarRefs = new LinkedHashSet<>(cssVarRefs);
        allVarRefs.addAll(usage.varRefs());
        var allVarPrefixes = new LinkedHashSet<>(cssVarPrefixes);
        allVarPrefixes.addAll(usage.varPrefixes());
        var unusedVars = new TreeSet<String>();
        for (var v : enforcedVarDefs.keySet()) {
            if (!allVarRefs.contains(v) && allVarPrefixes.stream().noneMatch(v::startsWith)) unusedVars.add(v);
        }

        var allKnownFirstParty = new HashSet<>(classDefs.keySet());
        for (var m : manifests) allKnownFirstParty.addAll(m.localCssClasses());
        var unstyled = new ArrayList<TemplateClassUse>();
        for (var m : manifests) {
            if (!m.failOnUnstyledCss() && m.checkedClassPrefixes().isEmpty()) continue;
            var known = new HashSet<String>();
            if (m.failOnUnstyledCss()) {
                boolean hasModCss = !m.localCssClasses().isEmpty() || !m.externalCssClasses().isEmpty();
                if (hasModCss) {
                    known.addAll(m.localCssClasses());
                    known.addAll(m.externalCssClasses());
                    known.addAll(m.runtimeCssClasses());
                } else {
                    known.addAll(allKnownFirstParty);
                    known.addAll(allRuntimeClasses);
                }
            } else {
                known.addAll(allKnownFirstParty);
                known.addAll(m.externalCssClasses());
                known.addAll(allRuntimeClasses);
            }
            for (var use : m.templateClasses()) {
                boolean check = m.failOnUnstyledCss() || matchesAnyPrefix(use.className(), m.checkedClassPrefixes());
                if (check && !known.contains(use.className())) unstyled.add(use);
            }
        }
        unstyled.sort(Comparator.comparing(TemplateClassUse::file)
                .thenComparingInt(TemplateClassUse::line)
                .thenComparing(TemplateClassUse::className));

        if (importantDecls.isEmpty() && unusedClasses.isEmpty() && unusedIds.isEmpty()
                && unusedVars.isEmpty() && unstyled.isEmpty()) return null;

        var msg = new StringBuilder();
        if (!importantDecls.isEmpty()) {
            msg.append("!important in first-party CSS (order the rule with @layer instead):\n");
            for (var d : importantDecls) msg.append(" - ").append(d).append('\n');
        }
        if (!unusedClasses.isEmpty()) {
            msg.append("Unused first-party CSS classes:\n");
            for (var n : unusedClasses) msg.append(" - ").append(n).append(" (").append(String.join(", ", classDefs.get(n))).append(")\n");
        }
        if (!unusedIds.isEmpty()) {
            msg.append("Unused first-party CSS #id selectors:\n");
            for (var id : unusedIds) msg.append(" - #").append(id).append(" (").append(String.join(", ", idDefs.get(id))).append(")\n");
        }
        if (!unusedVars.isEmpty()) {
            msg.append("Unused first-party CSS custom properties:\n");
            for (var v : unusedVars) msg.append(" - ").append(v).append(" (").append(String.join(", ", enforcedVarDefs.get(v))).append(")\n");
        }
        if (!unstyled.isEmpty()) {
            msg.append("Unstyled HTML classes:\n");
            for (var u : unstyled) msg.append(" - ").append(u.className()).append(" (").append(u.file()).append(':').append(u.line()).append(")\n");
        }
        return msg.toString();
    }

    // ===== 4. Thim ID Reference Check =====
    private static final String[] EXPR_MARKERS = {"${", "#{", "*{", "@{"};
    private static final Pattern SIMPLE_ID = Pattern.compile("[A-Za-z0-9_-]+");
    private static final Pattern SIMPLE_HASH_ID = Pattern.compile("#([A-Za-z0-9_-]+)");
    private static final Pattern HX_STATUS_TARGET = Pattern.compile("(?i)(?:^|[\\s,;])target\\s*:\\s*([^,;]+)");
    private static final Pattern HX_STATUS_NEXT_DIR = Pattern.compile("\\s+[A-Za-z][A-Za-z0-9_-]*\\s*:");
    private static final Pattern JS_DOT_ID_ASSIGN = Pattern.compile("\\.id\\s*=\\s*(['\"`])([^'\"`\\r\\n]+)\\1(?:\\s*\\+)?");
    private static final Pattern JS_SET_ATTR_ID = Pattern.compile("setAttribute\\s*\\(\\s*['\"]id['\"]\\s*,\\s*(['\"`])([^'\"`\\r\\n]+)\\1(?:\\s*\\+)?");
    private static final Pattern HTML_ATTR_ID_IN_STR = Pattern.compile("(?:^|[\\s<])id\\s*=\\s*(?:\\\\)?(['\"])([^'\"<>\\r\\n]+?)(?:\\\\)?\\1");
    private static final Pattern KOTLIN_ID_ARG = Pattern.compile("\\bid\\s*=\\s*\"([^\"\\r\\n]+)\"");
    private static final Pattern QUOTED_LITERAL = Pattern.compile("(['\"])([^'\"\\r\\n]+)\\1");

    private record IdRef(String file, int line, String expression, String id) {}
    private record ParsedArg(String value, int end) {}

    public static String verifyIdReferences(String rootDir, List<String> usageAbsPaths, List<String> moduleSpecs) throws IOException {
        Path root = Paths.get(rootDir).toAbsolutePath().normalize();
        List<ModuleManifest> manifests = buildManifests(root, moduleSpecs);

        Set<String> declaredIds = new LinkedHashSet<>();
        Set<String> declaredPrefixes = new LinkedHashSet<>();
        for (var m : manifests) declaredIds.addAll(m.runtimeIds());

        List<IdRef> refs = new ArrayList<>();
        List<Path> files = usageAbsPaths.stream().map(Paths::get).filter(Files::isRegularFile)
                .sorted(Comparator.comparing(Path::toAbsolutePath)).distinct().toList();

        for (Path path : files) {
            if (nodeModulesPath(path)) continue;
            String ext = extension(path);
            boolean isHtml = HTML_EXTENSIONS.contains(ext);
            boolean isJs = !isHtml && JS_EXTENSIONS.contains(ext);
            boolean isJvm = !isHtml && !isJs && JVM_EXTENSIONS.contains(ext);
            if (!isHtml && !isJs && !isJvm) continue;

            String rel = relativePath(root, path);
            String content = Files.readString(path, StandardCharsets.UTF_8);
            var owner = findOwner(rel, manifests);
            boolean enforce = !ignoredCssPath(path) && (owner == null || owner.failOnBrokenIdReferences());

            if (isHtml) {
                var scan = scanHtml(content);
                collectHtmlDeclaredIds(scan, declaredIds, declaredPrefixes);
                if (enforce) collectHtmlIdReferences(rel, scan, refs);
            } else if (isJs) {
                collectJsDeclaredIds(content, declaredIds, declaredPrefixes);
                if (enforce) collectJsIdReferences(rel, content, 1, refs);
            } else {
                collectJvmDeclaredIds(content, declaredIds, declaredPrefixes);
            }
        }

        List<IdRef> broken = new ArrayList<>();
        for (var r : refs) {
            if (!declaredIds.contains(r.id()) && declaredPrefixes.stream().noneMatch(r.id()::startsWith)) {
                broken.add(r);
            }
        }
        if (broken.isEmpty()) return null;
        broken.sort(Comparator.comparing(IdRef::file).thenComparingInt(IdRef::line).thenComparing(IdRef::id));
        var msg = new StringBuilder("Broken #id references:\n");
        for (var item : broken) {
            msg.append(" - ").append(item.file()).append(':').append(item.line())
                    .append(' ').append(item.expression()).append(" -> #").append(item.id()).append('\n');
        }
        return msg.toString();
    }

    private static void collectHtmlDeclaredIds(ScanResult scan, Set<String> ids, Set<String> prefixes) {
        for (var tag : scan.tags()) {
            var thId = tag.attributes().get("th:id");
            if (thId == null) {
                var idAttr = tag.attributes().get("id");
                if (idAttr != null && idAttr.value() != null) {
                    var v = idAttr.value().trim();
                    if (!v.isEmpty() && !containsTemplateExpr(v)) ids.add(v);
                }
            } else if (thId.value() != null) {
                collectDynamicIdExpr(thId.value(), ids, prefixes);
            }
            var thField = tag.attributes().get("th:field");
            if (thField != null && thField.value() != null) {
                var fn = stripFieldExpr(thField.value());
                if (!fn.isEmpty()) {
                    var typeAttr = tag.attributes().get("type");
                    var valAttr = tag.attributes().get("value");
                    if (tag.name().equals("input") && typeAttr != null && "radio".equalsIgnoreCase(typeAttr.value())
                            && valAttr != null && valAttr.value() != null) {
                        ids.add(fn + "." + valAttr.value());
                    }
                    ids.add(fn);
                }
            }
        }
        for (var s : scan.scripts()) collectJsDeclaredIds(s.body(), ids, prefixes);
    }

    private static void collectDynamicIdExpr(String expr, Set<String> ids, Set<String> prefixes) {
        var trimmed = expr.trim();
        if (trimmed.isEmpty()) return;
        if (trimmed.startsWith("|") && trimmed.endsWith("|") && trimmed.length() >= 2) {
            var inner = trimmed.substring(1, trimmed.length() - 1);
            var idx = firstExprIdx(inner);
            if (idx < 0) { if (!inner.isBlank()) ids.add(inner.trim()); }
            else if (idx > 0) prefixes.add(inner.substring(0, idx));
            return;
        }
        if ((trimmed.startsWith("'") && trimmed.endsWith("'") && trimmed.indexOf('\'', 1) == trimmed.length() - 1)
                || (trimmed.startsWith("\"") && trimmed.endsWith("\"") && trimmed.indexOf('"', 1) == trimmed.length() - 1)) {
            var v = trimmed.substring(1, trimmed.length() - 1).trim();
            if (!v.isEmpty()) ids.add(v);
            return;
        }
        var exprIdx = firstExprIdx(trimmed);
        if (exprIdx > 0 && !trimmed.startsWith("'") && !trimmed.startsWith("\"")) {
            var pref = trimmed.substring(0, exprIdx).trim();
            if (!pref.isEmpty() && SIMPLE_ID.matcher(pref).matches()) prefixes.add(pref);
        }
        var m = QUOTED_LITERAL.matcher(trimmed);
        while (m.find()) {
            var v = m.group(2);
            if (v.isEmpty()) continue;
            var after = trimmed.substring(m.end()).trim();
            if (after.startsWith("+")) prefixes.add(v);
            else if (SIMPLE_ID.matcher(v).matches()) ids.add(v);
        }
    }

    private static void collectJsDeclaredIds(String js, Set<String> ids, Set<String> prefixes) {
        var stripped = stripCodeComments(js);
        collectJsPat(JS_DOT_ID_ASSIGN, stripped, ids, prefixes);
        collectJsPat(JS_SET_ATTR_ID, stripped, ids, prefixes);
        collectHtmlIdsInStr(stripped, ids, prefixes);
    }

    private static void collectJsPat(Pattern pat, String code, Set<String> ids, Set<String> prefixes) {
        var m = pat.matcher(code);
        while (m.find()) {
            var full = m.group(0);
            var quote = m.group(1);
            var val = m.group(2);
            if (quote.equals("`") && val.contains("${")) {
                var p = val.substring(0, val.indexOf("${"));
                if (!p.isEmpty()) prefixes.add(p);
            } else if (full.endsWith("+")) {
                if (!val.isEmpty()) prefixes.add(val);
            } else if (!val.isEmpty()) {
                ids.add(val);
            }
        }
    }

    private static void collectJvmDeclaredIds(String src, Set<String> ids, Set<String> prefixes) {
        var stripped = stripCodeComments(src);
        collectHtmlIdsInStr(stripped, ids, prefixes);
        var m = KOTLIN_ID_ARG.matcher(stripped);
        while (m.find()) {
            var v = m.group(1);
            var dollar = v.indexOf('$');
            if (dollar < 0) { if (SIMPLE_ID.matcher(v).matches()) ids.add(v); }
            else if (dollar > 0) {
                var p = v.substring(0, dollar);
                if (SIMPLE_ID.matcher(p).matches()) prefixes.add(p);
            }
        }
    }

    private static void collectHtmlIdsInStr(String src, Set<String> ids, Set<String> prefixes) {
        var m = HTML_ATTR_ID_IN_STR.matcher(src);
        while (m.find()) {
            var v = m.group(2).trim();
            if (v.isEmpty()) continue;
            var dollar = v.indexOf('$');
            if (dollar < 0) { if (SIMPLE_ID.matcher(v).matches()) ids.add(v); }
            else if (dollar > 0) {
                var p = v.substring(0, dollar);
                if (SIMPLE_ID.matcher(p).matches()) prefixes.add(p);
            }
        }
    }

    private static void collectHtmlIdReferences(String file, ScanResult scan, List<IdRef> refs) {
        for (var tag : scan.tags()) {
            var attrs = tag.attributes();
            checkSingleHashAttr(file, attrs, "hx-target", refs);
            checkCommaHashAttr(file, attrs, "hx-include", refs);
            checkCommaHashAttr(file, attrs, "hx-indicator", refs);
            checkPopoverTarget(file, attrs, refs);
            for (var e : attrs.entrySet()) {
                var name = e.getKey();
                if (name.startsWith("hx-status:") && !attrs.containsKey("th:" + name) && e.getValue().value() != null) {
                    extractHxStatusTargets(file, name, e.getValue().value(), e.getValue().line(), refs);
                }
            }
        }
        for (var s : scan.scripts()) collectJsIdReferences(file, s.body(), s.startLine(), refs);
    }

    private static void checkSingleHashAttr(String file, Map<String, HtmlAttr> attrs, String name, List<IdRef> refs) {
        if (attrs.containsKey("th:" + name)) return;
        var a = attrs.get(name);
        if (a == null || a.value() == null) return;
        var t = a.value().trim();
        var m = SIMPLE_HASH_ID.matcher(t);
        if (m.matches()) refs.add(new IdRef(file, a.line(), name + "=\"" + t + "\"", m.group(1)));
    }

    private static void checkCommaHashAttr(String file, Map<String, HtmlAttr> attrs, String name, List<IdRef> refs) {
        if (attrs.containsKey("th:" + name)) return;
        var a = attrs.get(name);
        if (a == null || a.value() == null) return;
        for (var part : a.value().split(",")) {
            var t = part.trim();
            var m = SIMPLE_HASH_ID.matcher(t);
            if (m.matches()) refs.add(new IdRef(file, a.line(), name + "=\"" + a.value() + "\"", m.group(1)));
        }
    }

    private static void checkPopoverTarget(String file, Map<String, HtmlAttr> attrs, List<IdRef> refs) {
        if (attrs.containsKey("th:popovertarget")) return;
        var a = attrs.get("popovertarget");
        if (a == null || a.value() == null) return;
        var t = a.value().trim();
        if (SIMPLE_ID.matcher(t).matches()) refs.add(new IdRef(file, a.line(), "popovertarget=\"" + t + "\"", t));
    }

    private static void extractHxStatusTargets(String file, String attrName, String attrVal, int line, List<IdRef> refs) {
        var m = HX_STATUS_TARGET.matcher(attrVal);
        while (m.find()) {
            var cand = m.group(1);
            var nd = HX_STATUS_NEXT_DIR.matcher(cand);
            if (nd.find()) cand = cand.substring(0, nd.start());
            cand = cand.trim();
            var idm = SIMPLE_HASH_ID.matcher(cand);
            if (idm.matches()) refs.add(new IdRef(file, line, attrName + "=\"" + attrVal + "\"", idm.group(1)));
        }
    }

    private static void collectJsIdReferences(String file, String js, int startLine, List<IdRef> refs) {
        var length = js.length();
        var index = 0;
        var line = startLine;
        char quote = 0;
        while (index < length) {
            var ch = js.charAt(index);
            if (ch == '\n') { line++; index++; continue; }
            if (quote != 0) {
                if (ch == '\\' && index + 1 < length) {
                    if (js.charAt(index + 1) == '\n') line++;
                    index += 2;
                } else {
                    if (ch == quote) quote = 0;
                    index++;
                }
                continue;
            }
            if (js.startsWith("//", index)) {
                var end = js.indexOf('\n', index + 2);
                index = end < 0 ? length : end;
                continue;
            }
            if (js.startsWith("/*", index)) {
                var end = js.indexOf("*/", index + 2);
                var next = end < 0 ? length : end + 2;
                line += countNewlines(js, index, next);
                index = next;
                continue;
            }
            if (ch == '"' || ch == '\'' || ch == '`') { quote = ch; index++; continue; }

            if (ch == 'd' && js.startsWith("document.getElementById", index)
                    && (index == 0 || !isJsIdentChar(js.charAt(index - 1)))) {
                var arg = parseSingleSimpleStringArg(js, index + "document.getElementById".length());
                if (arg != null && SIMPLE_ID.matcher(arg.value()).matches()) {
                    refs.add(new IdRef(file, line, "document.getElementById(\"" + arg.value() + "\")", arg.value()));
                    line += countNewlines(js, index, arg.end());
                    index = arg.end();
                    continue;
                }
            } else if (ch == 'q' && js.startsWith("querySelector", index)
                    && (index == 0 || !isJsIdentChar(js.charAt(index - 1)))) {
                var after = index + "querySelector".length();
                if (after < length && !isJsIdentChar(js.charAt(after))) {
                    var arg = parseSingleSimpleStringArg(js, after);
                    if (arg != null) {
                        var idm = SIMPLE_HASH_ID.matcher(arg.value().trim());
                        if (idm.matches()) {
                            refs.add(new IdRef(file, line, "querySelector(\"#" + idm.group(1) + "\")", idm.group(1)));
                            line += countNewlines(js, index, arg.end());
                            index = arg.end();
                            continue;
                        }
                    }
                }
            }
            index++;
        }
    }

    private static ParsedArg parseSingleSimpleStringArg(String js, int start) {
        var pos = skipSpaces(js, start);
        if (pos >= js.length() || js.charAt(pos) != '(') return null;
        pos = skipSpaces(js, pos + 1);
        if (pos >= js.length()) return null;
        var quote = js.charAt(pos);
        if (quote != '"' && quote != '\'' && quote != '`') return null;
        pos++;
        var vs = pos;
        while (pos < js.length()) {
            var ch = js.charAt(pos);
            if (ch == '\\' && pos + 1 < js.length()) { pos += 2; continue; }
            if (ch == '\n' || ch == '\r') return null;
            if (ch == quote) break;
            pos++;
        }
        if (pos >= js.length() || js.charAt(pos) != quote) return null;
        var val = js.substring(vs, pos);
        if (quote == '`' && val.contains("${")) return null;
        pos = skipSpaces(js, pos + 1);
        if (pos >= js.length() || js.charAt(pos) != ')') return null;
        return new ParsedArg(val, pos + 1);
    }

    // ===== CSS Parser + Usage Scanner =====
    private record ExtendedUsage(Set<String> tokens, Set<String> prefixes, Set<String> idTokens, Set<String> idPrefixes, Set<String> varRefs, Set<String> varPrefixes) {}
    private record CssDefs(Set<String> classes, Set<String> ids, Set<String> variables, Set<String> varRefs, Set<String> varPrefixes) {}
    private record CssIdent(String value, int end) {}
    private static final class CssAcc {
        final Set<String> classes = new LinkedHashSet<>();
        final Set<String> ids = new LinkedHashSet<>();
        final Set<String> variables = new LinkedHashSet<>();
        final Set<String> varRefs = new LinkedHashSet<>();
        final Set<String> varPrefixes = new LinkedHashSet<>();
    }

    private static ExtendedUsage scanUsageFiles(List<String> usagePaths) throws IOException {
        var tokens = new LinkedHashSet<String>();
        var prefixes = new LinkedHashSet<String>();
        var idTokens = new LinkedHashSet<String>();
        var idPrefixes = new LinkedHashSet<String>();
        var varRefs = new LinkedHashSet<String>();
        var varPrefixes = new LinkedHashSet<String>();

        List<Path> sorted = usagePaths.stream().map(Paths::get).filter(Files::isRegularFile)
                .sorted(Comparator.comparing(Path::toAbsolutePath)).distinct().toList();
        for (Path path : sorted) {
            var ext = extension(path);
            if (nodeModulesPath(path) || !USAGE_EXTENSIONS.contains(ext)) continue;
            var content = Files.readString(path, StandardCharsets.UTF_8);
            collectLiterals(content, tokens, prefixes, idTokens, idPrefixes);
            collectVarReferences(content, varRefs, varPrefixes);
            if (ext.equals("html") || ext.equals("htm")) {
                var scan = scanHtml(content);
                for (var tag : scan.tags()) {
                    var field = tag.attributes().get("th:field");
                    if (field != null && field.value() != null) {
                        var fn = stripFieldExpr(field.value());
                        if (!fn.isEmpty()) {
                            idTokens.add(fn);
                            var ta = tag.attributes().get("type");
                            var va = tag.attributes().get("value");
                            if (tag.name().equals("input") && ta != null && "radio".equalsIgnoreCase(ta.value())
                                    && va != null && va.value() != null) {
                                idTokens.add(fn + "." + va.value());
                            }
                        }
                    }
                    var thId = tag.attributes().get("th:id");
                    if (thId != null && thId.value() != null) {
                        collectDynamicIdExpr(thId.value(), idTokens, idPrefixes);
                    }
                }
            }
        }
        return new ExtendedUsage(tokens, prefixes, idTokens, idPrefixes, varRefs, varPrefixes);
    }

    private static CssDefs parseCss(String css) {
        var acc = new CssAcc();
        parseCssBlock(css, 0, css.length(), false, acc);
        return new CssDefs(acc.classes, acc.ids, acc.variables, acc.varRefs, acc.varPrefixes);
    }

    private static void parseCssBlock(String css, int start, int end, boolean declOnly, CssAcc acc) {
        var index = start;
        while (index < end) {
            index = skipCssTrivia(css, index, end);
            if (index >= end) break;
            if (css.charAt(index) == '}') { index++; continue; }
            var preludeStart = index;
            int parenDepth = 0, bracketDepth = 0;
            char quote = 0;
            while (index < end) {
                var ch = css.charAt(index);
                if (quote != 0) {
                    if (ch == '\\' && index + 1 < end) index += 2;
                    else { if (ch == quote) quote = 0; index++; }
                    continue;
                }
                if (css.startsWith("/*", index)) {
                    var ce = css.indexOf("*/", index + 2);
                    index = ce < 0 || ce + 2 > end ? end : ce + 2;
                    continue;
                }
                if (ch == '"' || ch == '\'') { quote = ch; index++; continue; }
                if (ch == '(') { parenDepth++; index++; continue; }
                if (ch == ')') { if (parenDepth > 0) parenDepth--; index++; continue; }
                if (ch == '[') { bracketDepth++; index++; continue; }
                if (ch == ']') { if (bracketDepth > 0) bracketDepth--; index++; continue; }
                if (parenDepth == 0 && bracketDepth == 0 && (ch == ';' || ch == '{' || ch == '}')) break;
                index++;
            }
            var prelude = css.substring(preludeStart, index);
            var term = index < end ? css.charAt(index) : '\0';
            if (term == ';' || term == '}' || term == '\0') {
                parseDeclaration(prelude, acc);
                if (term == ';') index++; else break;
                continue;
            }
            var blockStart = index + 1;
            var blockEnd = findMatchingBrace(css, blockStart, end);
            index = blockEnd < end ? blockEnd + 1 : end;
            var clean = stripLeadingCssTrivia(prelude);
            if (clean.startsWith("@")) {
                var at = readAtRuleName(clean);
                if (at.equals("@property")) {
                    var vn = readCustomPropertyToken(clean.substring("@property".length()).trim());
                    if (vn != null) acc.variables.add(vn);
                    parseCssBlock(css, blockStart, blockEnd, true, acc);
                } else if (at.equals("@keyframes") || at.endsWith("-keyframes")) {
                    parseKeyframesBlock(css, blockStart, blockEnd, acc);
                } else if (DECLARATION_ONLY_AT_RULES.contains(at)) {
                    parseCssBlock(css, blockStart, blockEnd, true, acc);
                } else if (at.equals("@scope")) {
                    extractScopeSelectors(clean, acc);
                    parseCssBlock(css, blockStart, blockEnd, false, acc);
                } else {
                    parseCssBlock(css, blockStart, blockEnd, false, acc);
                }
            } else if (declOnly) {
                parseDeclaration(prelude, acc);
            } else if (clean.startsWith("--") && clean.indexOf(':') > 0) {
                parseDeclaration(prelude + "{" + css.substring(blockStart, blockEnd) + "}", acc);
            } else {
                extractSelectors(prelude, acc);
                parseCssBlock(css, blockStart, blockEnd, false, acc);
            }
        }
    }

    private static void parseKeyframesBlock(String css, int start, int end, CssAcc acc) {
        var index = start;
        while (index < end) {
            index = skipCssTrivia(css, index, end);
            if (index >= end) break;
            var brace = css.indexOf('{', index);
            if (brace < 0 || brace >= end) break;
            var bs = brace + 1;
            var be = findMatchingBrace(css, bs, end);
            parseCssBlock(css, bs, be, true, acc);
            index = be < end ? be + 1 : end;
        }
    }

    private static void extractScopeSelectors(String prelude, CssAcc acc) {
        var index = 0;
        while ((index = prelude.indexOf('(', index)) >= 0) {
            var depth = 1;
            var pos = index + 1;
            while (pos < prelude.length() && depth > 0) {
                var ch = prelude.charAt(pos);
                if (ch == '(') depth++; else if (ch == ')') depth--;
                pos++;
            }
            if (depth == 0) extractSelectors(prelude.substring(index + 1, pos - 1), acc);
            index = pos;
        }
    }

    private static void parseDeclaration(String text, CssAcc acc) {
        var clean = stripCssComments(text).trim();
        if (clean.isEmpty() || clean.startsWith("@")) return;
        var colon = indexOfTopLevelColon(clean);
        if (colon <= 0) return;
        var prop = clean.substring(0, colon).trim();
        var val = clean.substring(colon + 1);
        if (isCustomPropertyName(prop)) acc.variables.add(prop);
        collectVarReferences(val, acc.varRefs, acc.varPrefixes);
    }

    private static void extractSelectors(String prelude, CssAcc acc) {
        var index = 0;
        var length = prelude.length();
        char quote = 0;
        var bracketDepth = 0;
        while (index < length) {
            var ch = prelude.charAt(index);
            if (quote != 0) {
                if (ch == '\\' && index + 1 < length) index += 2;
                else { if (ch == quote) quote = 0; index++; }
                continue;
            }
            if (prelude.startsWith("/*", index)) {
                var ce = prelude.indexOf("*/", index + 2);
                index = ce < 0 ? length : ce + 2;
                continue;
            }
            if (ch == '"' || ch == '\'') { quote = ch; index++; continue; }
            if (ch == '[') { bracketDepth++; index++; continue; }
            if (ch == ']') { if (bracketDepth > 0) bracketDepth--; index++; continue; }
            if (bracketDepth > 0) { index++; continue; }
            if (ch == '.' && classStart(prelude, index + 1)) {
                var id = readCssIdentifier(prelude, index + 1);
                if (!id.value().isBlank()) acc.classes.add(id.value());
                index = id.end();
                continue;
            }
            if (ch == '#' && classStart(prelude, index + 1)) {
                var id = readCssIdentifier(prelude, index + 1);
                if (!id.value().isBlank()) acc.ids.add(id.value());
                index = id.end();
                continue;
            }
            index++;
        }
    }

    private static void collectVarReferences(String source, Set<String> varRefs, Set<String> varPrefixes) {
        var length = source.length();
        var index = 0;
        char quote = 0;
        while (index < length) {
            var ch = source.charAt(index);
            if (quote == 0) {
                if (ch == '<' && source.startsWith("<!--", index)) {
                    var e = source.indexOf("-->", index + 4);
                    index = e < 0 ? length : e + 3; continue;
                }
                if (ch == '/' && source.startsWith("/*", index)) {
                    var e = source.indexOf("*/", index + 2);
                    index = e < 0 ? length : e + 2; continue;
                }
                if (ch == '/' && source.startsWith("//", index) && (index == 0 || source.charAt(index - 1) != ':')) {
                    var e = source.indexOf('\n', index + 2);
                    index = e < 0 ? length : e + 1; continue;
                }
                if (ch == '"' || ch == '\'' || ch == '`') { quote = ch; index++; continue; }
            } else {
                if (ch == '\\' && index + 1 < length) { index += 2; continue; }
                if (ch == quote) { quote = 0; index++; continue; }
            }
            if ((ch == 'v' || ch == 'V') && source.regionMatches(true, index, "var(", 0, 4)
                    && (index == 0 || !isIdentChar(source.charAt(index - 1)))) {
                var pos = index + 4;
                while (pos < length && Character.isWhitespace(source.charAt(pos))) pos++;
                if (pos + 2 < length && source.charAt(pos) == '-' && source.charAt(pos + 1) == '-') {
                    var nameEnd = readCustomPropertyEnd(source, pos);
                    if (nameEnd > pos + 2) {
                        var name = source.substring(pos, nameEnd);
                        if (isInterpolatedNext(source, nameEnd)) varPrefixes.add(name);
                        else varRefs.add(name);
                        index = nameEnd;
                        continue;
                    }
                }
            } else if (ch == 'g' && source.startsWith("getPropertyValue(", index)
                    && (index == 0 || !isIdentChar(source.charAt(index - 1)))) {
                var pos = index + "getPropertyValue(".length();
                while (pos < length && Character.isWhitespace(source.charAt(pos))) pos++;
                if (pos < length && (source.charAt(pos) == '\'' || source.charAt(pos) == '"' || source.charAt(pos) == '`')) {
                    var aq = source.charAt(pos++);
                    if (pos + 2 < length && source.charAt(pos) == '-' && source.charAt(pos + 1) == '-') {
                        var nameEnd = readCustomPropertyEnd(source, pos);
                        if (nameEnd > pos + 2) {
                            var name = source.substring(pos, nameEnd);
                            if (nameEnd < length && source.charAt(nameEnd) == aq) varRefs.add(name);
                            else if (isInterpolatedNext(source, nameEnd)) varPrefixes.add(name);
                        }
                    }
                }
            }
            index++;
        }
    }

    private static void collectLiterals(String src, Set<String> tokens, Set<String> prefixes, Set<String> idTokens, Set<String> idPrefixes) {
        var index = 0;
        while (index < src.length()) {
            var ch = src.charAt(index);
            if (ch == '<' && src.startsWith("<!--", index)) {
                var e = src.indexOf("-->", index + 4); index = e < 0 ? src.length() : e + 3; continue;
            }
            if (ch == '/' && src.startsWith("//", index)) {
                var e = src.indexOf('\n', index + 2); index = e < 0 ? src.length() : e + 1; continue;
            }
            if (ch == '/' && src.startsWith("/*", index)) {
                var e = src.indexOf("*/", index + 2); index = e < 0 ? src.length() : e + 2; continue;
            }
            if (ch != '"' && ch != '\'' && ch != '`') { index++; continue; }
            var start = ++index;
            var end = src.length();
            while (index < src.length()) {
                var c = src.charAt(index);
                if (c == '\\' && index + 1 < src.length()) index += 2;
                else if (c == ch) { end = index; index++; break; }
                else index++;
            }
            addLiteral(src.substring(start, end), tokens, prefixes, idTokens, idPrefixes);
        }
    }

    private static void addLiteral(String lit, Set<String> tokens, Set<String> prefixes, Set<String> idTokens, Set<String> idPrefixes) {
        collectInterpLiterals(lit, tokens, prefixes, idTokens, idPrefixes);
        var segs = interpSegments(lit);
        for (int i = 0; i < segs.size(); i++) {
            var seg = segs.get(i);
            for (var tok : classTokens(seg)) {
                tokens.add(tok);
                if (dynamicPrefix(tok)) prefixes.add(tok);
            }
            var sIds = idTokens(seg);
            idTokens.addAll(sIds);
            if (i < segs.size() - 1 && !sIds.isEmpty()) {
                var last = sIds.getLast();
                if ((last.endsWith("-") || last.endsWith("_")) && last.length() >= 2 && seg.endsWith(last)) {
                    idPrefixes.add(last);
                }
            }
        }
    }

    private static void collectInterpLiterals(String lit, Set<String> tokens, Set<String> prefixes, Set<String> idTokens, Set<String> idPrefixes) {
        var index = 0;
        while ((index = lit.indexOf("${", index)) >= 0) {
            var start = index + 2;
            index = start;
            var depth = 1;
            char quote = 0;
            while (index < lit.length() && depth > 0) {
                var c = lit.charAt(index);
                if (quote != 0) {
                    if (c == '\\' && index + 1 < lit.length()) { index += 2; continue; }
                    if (c == quote) quote = 0;
                } else if (c == '"' || c == '\'' || c == '`') quote = c;
                else if (c == '{') depth++;
                else if (c == '}') depth--;
                index++;
            }
            var end = depth == 0 ? index - 1 : lit.length();
            collectLiterals(lit.substring(start, end), tokens, prefixes, idTokens, idPrefixes);
        }
    }

    private static List<String> interpSegments(String lit) {
        var segs = new ArrayList<String>();
        int index = 0, start = 0;
        while (index < lit.length()) {
            if (lit.charAt(index) != '$') { index++; continue; }
            segs.add(lit.substring(start, index));
            index++;
            if (index < lit.length() && lit.charAt(index) == '{') {
                var depth = 1; index++;
                while (index < lit.length() && depth > 0) {
                    if (lit.charAt(index) == '{') depth++;
                    if (lit.charAt(index) == '}') depth--;
                    index++;
                }
            } else {
                while (index < lit.length() && (Character.isLetterOrDigit(lit.charAt(index)) || lit.charAt(index) == '_')) index++;
            }
            start = index;
        }
        segs.add(lit.substring(start));
        return segs;
    }

    private static List<String> classTokens(String value) {
        var tokens = new ArrayList<String>();
        var i = 0;
        while (i < value.length()) {
            if (!classStart(value, i)) { i++; continue; }
            var s = i++;
            while (i < value.length() && classPart(value.charAt(i))) i++;
            tokens.add(value.substring(s, i));
        }
        return tokens;
    }

    private static List<String> idTokens(String value) {
        var tokens = new ArrayList<String>();
        var i = 0;
        while (i < value.length()) {
            if (!isIdentChar(value.charAt(i))) { i++; continue; }
            var s = i++;
            while (i < value.length() && isIdentChar(value.charAt(i))) i++;
            tokens.add(value.substring(s, i));
        }
        return tokens;
    }

    private static List<Integer> importantLines(String css) {
        var lines = new ArrayList<Integer>();
        int line = 1, index = 0;
        char quote = 0;
        while (index < css.length()) {
            var ch = css.charAt(index);
            if (ch == '\n') line++;
            if (quote != 0) {
                if (ch == '\\' && index + 1 < css.length()) {
                    if (css.charAt(index + 1) == '\n') line++;
                    index += 2; continue;
                }
                if (ch == quote) quote = 0;
                index++;
            } else if (css.startsWith("/*", index)) {
                var end = css.indexOf("*/", index + 2);
                var stop = end < 0 ? css.length() : end + 2;
                for (var p = index + 1; p < stop; p++) if (css.charAt(p) == '\n') line++;
                index = stop;
            } else {
                if (ch == '"' || ch == '\'') quote = ch;
                else if (ch == '!') {
                    var next = index + 1;
                    while (next < css.length() && Character.isWhitespace(css.charAt(next))) next++;
                    if (css.regionMatches(true, next, "important", 0, 9)) lines.add(line);
                }
                index++;
            }
        }
        return lines;
    }

    private static String stripCssComments(String text) {
        if (!text.contains("/*")) return text;
        var out = new StringBuilder(text.length());
        int i = 0; char q = 0;
        while (i < text.length()) {
            var ch = text.charAt(i);
            if (q != 0) {
                out.append(ch);
                if (ch == '\\' && i + 1 < text.length()) { out.append(text.charAt(i + 1)); i += 2; }
                else { if (ch == q) q = 0; i++; }
            } else if (text.startsWith("/*", i)) {
                var e = text.indexOf("*/", i + 2);
                i = e < 0 ? text.length() : e + 2;
            } else {
                if (ch == '"' || ch == '\'') q = ch;
                out.append(ch); i++;
            }
        }
        return out.toString();
    }

    private static String stripCodeComments(String src) {
        var out = new StringBuilder(src.length());
        int i = 0, len = src.length();
        char q = 0;
        while (i < len) {
            var ch = src.charAt(i);
            if (q != 0) {
                out.append(ch);
                if (ch == '\\' && i + 1 < len) { out.append(src.charAt(i + 1)); i += 2; }
                else { if (ch == q) q = 0; i++; }
            } else if (ch == '/' && src.startsWith("//", i)) {
                var e = src.indexOf('\n', i + 2); i = e < 0 ? len : e;
            } else if (ch == '/' && src.startsWith("/*", i)) {
                var e = src.indexOf("*/", i + 2); i = e < 0 ? len : e + 2;
            } else {
                if (ch == '"' || ch == '\'' || ch == '`') q = ch;
                out.append(ch); i++;
            }
        }
        return out.toString();
    }

    private static int indexOfTopLevelColon(String text) {
        char q = 0; int p = 0;
        for (int i = 0; i < text.length(); i++) {
            var ch = text.charAt(i);
            if (q != 0) { if (ch == '\\' && i + 1 < text.length()) i++; else if (ch == q) q = 0; }
            else if (ch == '"' || ch == '\'') q = ch;
            else if (ch == '(') p++;
            else if (ch == ')') { if (p > 0) p--; }
            else if (ch == ':' && p == 0) return i;
        }
        return -1;
    }

    private static int findMatchingBrace(String css, int start, int end) {
        int depth = 1, i = start; char q = 0;
        while (i < end) {
            var ch = css.charAt(i);
            if (q != 0) { if (ch == '\\' && i + 1 < end) i += 2; else { if (ch == q) q = 0; i++; } continue; }
            if (css.startsWith("/*", i)) { var ce = css.indexOf("*/", i + 2); i = ce < 0 || ce + 2 > end ? end : ce + 2; continue; }
            if (ch == '"' || ch == '\'') { q = ch; i++; continue; }
            if (ch == '{') depth++;
            else if (ch == '}') { if (--depth == 0) return i; }
            i++;
        }
        return end;
    }

    private static int skipCssTrivia(String css, int i, int end) {
        while (i < end) {
            if (Character.isWhitespace(css.charAt(i))) i++;
            else if (css.startsWith("/*", i)) { var ce = css.indexOf("*/", i + 2); i = ce < 0 || ce + 2 > end ? end : ce + 2; }
            else break;
        }
        return i;
    }

    private static String stripLeadingCssTrivia(String text) { return text.substring(skipCssTrivia(text, 0, text.length())); }
    private static String readAtRuleName(String s) {
        int p = 1; while (p < s.length() && (Character.isLetterOrDigit(s.charAt(p)) || s.charAt(p) == '-')) p++;
        return s.substring(0, p).toLowerCase(Locale.ROOT);
    }
    private static boolean isIdentChar(char ch) { return Character.isLetterOrDigit(ch) || ch == '-' || ch == '_'; }
    private static boolean isJsIdentChar(char ch) { return Character.isLetterOrDigit(ch) || ch == '_' || ch == '$'; }
    private static boolean isCustomPropertyName(String n) {
        if (n.length() <= 2 || !n.startsWith("--")) return false;
        for (int i = 2; i < n.length(); i++) if (!isIdentChar(n.charAt(i))) return false;
        return true;
    }
    private static String readCustomPropertyToken(String t) {
        if (!t.startsWith("--")) return null;
        int e = readCustomPropertyEnd(t, 0);
        return e > 2 ? t.substring(0, e) : null;
    }
    private static int readCustomPropertyEnd(String s, int start) {
        int p = start + 2;
        while (p < s.length() && isIdentChar(s.charAt(p))) p++;
        return p;
    }
    private static boolean isInterpolatedNext(String s, int i) {
        if (i >= s.length() || s.charAt(i) != '$') return false;
        return i + 1 < s.length() && (s.charAt(i + 1) == '{' || Character.isLetter(s.charAt(i + 1)) || s.charAt(i + 1) == '_');
    }
    private static boolean dynamicPrefix(String t) { return t.length() >= 5 && t.endsWith("-") && t.indexOf('-') < t.length() - 1; }
    private static boolean classStart(String s, int i) {
        if (i >= s.length()) return false;
        char c = s.charAt(i);
        if (c == '\\' || c == '_' || Character.isLetter(c)) return true;
        return c == '-' && i + 1 < s.length() && (s.charAt(i + 1) == '_' || Character.isLetter(s.charAt(i + 1)));
    }
    private static boolean classPart(char c) {
        return Character.isLetterOrDigit(c) || "-_:[]()%.+/, #".indexOf(c) >= 0 && c != ' ';
    }
    private static CssIdent readCssIdentifier(String s, int start) {
        var sb = new StringBuilder();
        int i = start;
        while (i < s.length()) {
            char c = s.charAt(i);
            if (c == '\\' && i + 1 < s.length()) {
                int h = i + 1;
                while (h < s.length() && h - i <= 6 && isHex(s.charAt(h))) h++;
                if (h > i + 1) {
                    int cp = Integer.parseInt(s.substring(i + 1, h), 16);
                    if (cp == 0 || !Character.isValidCodePoint(cp) || (cp >= 0xD800 && cp <= 0xDFFF)) cp = 0xFFFD;
                    sb.appendCodePoint(cp);
                    i = h < s.length() && Character.isWhitespace(s.charAt(h)) ? h + 1 : h;
                } else { sb.append(s.charAt(i + 1)); i += 2; }
            } else if (c == '_' || c == '-' || Character.isLetterOrDigit(c)) { sb.append(c); i++; }
            else break;
        }
        return new CssIdent(sb.toString(), i);
    }
    private static boolean isHex(char c) { return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'); }
    private static boolean isDynamicExpr(String t) { return t.contains("${") || t.contains("#{") || t.contains("*{") || t.contains("@{") || t.contains("|"); }
    private static boolean containsTemplateExpr(String v) { return v.contains("${") || v.contains("#{") || v.contains("*{") || v.contains("@{"); }
    private static int firstExprIdx(String v) {
        int min = -1;
        for (var m : EXPR_MARKERS) { int idx = v.indexOf(m); if (idx >= 0 && (min < 0 || idx < min)) min = idx; }
        return min;
    }
    private static String stripFieldExpr(String e) {
        var t = e.trim();
        return (t.startsWith("*{") && t.endsWith("}")) ? t.substring(2, t.length() - 1).trim() : t;
    }
    private static int skipSpaces(String s, int i) { while (i < s.length() && Character.isWhitespace(s.charAt(i))) i++; return i; }
    private static boolean matchesAnyPrefix(String v, Iterable<String> prefixes) {
        for (var p : prefixes) if (!p.isEmpty() && v.startsWith(p)) return true;
        return false;
    }
    private static String relativePath(Path root, Path file) {
        var abs = file.toAbsolutePath().normalize();
        return (abs.startsWith(root) ? root.relativize(abs) : abs.getFileName()).toString().replace(File.separatorChar, '/');
    }
    private static boolean ignoredCssPath(Path file) {
        for (var part : file) {
            var n = part.toString();
            if (n.equalsIgnoreCase("vendor") || n.equals("node_modules")) return true;
        }
        return false;
    }
    private static boolean nodeModulesPath(Path file) {
        for (var part : file) if (part.toString().equals("node_modules")) return true;
        return false;
    }
    private static String extension(Path file) {
        var n = file.getFileName().toString();
        int d = n.lastIndexOf('.');
        return d < 0 ? "" : n.substring(d + 1).toLowerCase(Locale.ROOT);
    }
    private static Set<String> splitSet(String s, String delim) {
        var out = new LinkedHashSet<String>();
        if (s != null && !s.isEmpty()) {
            for (var p : s.split(Pattern.quote(delim))) if (!p.isBlank()) out.add(p.trim());
        }
        return out;
    }
    private static List<String> splitList(String s, String delim) {
        var out = new ArrayList<String>();
        if (s != null && !s.isEmpty()) {
            for (var p : s.split(Pattern.quote(delim))) if (!p.isBlank()) out.add(p.trim());
        }
        return out;
    }
}
