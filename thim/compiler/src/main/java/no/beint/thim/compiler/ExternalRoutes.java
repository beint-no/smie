package no.beint.thim.compiler;

import java.io.*;
import java.lang.classfile.*;
import java.lang.classfile.attribute.*;
import java.lang.classfile.constantpool.*;
import java.lang.constant.ClassDesc;
import java.lang.reflect.AccessFlag;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.util.*;
import java.util.concurrent.ConcurrentHashMap;
import java.util.jar.JarFile;
import java.util.regex.Pattern;

/** Writes the Spring MVC routes of compiled modules, so that templates in another module can link to them. */
final class ExternalRoutes {
    private ExternalRoutes() {}

    private static final String THIM_HEADER = "thim-external-routes\t1";
    private static final String REQUEST_MAPPING = "Lorg/springframework/web/bind/annotation/RequestMapping;";
    private static final String PATH_VARIABLE = "Lorg/springframework/web/bind/annotation/PathVariable;";
    private static final String REQUEST_PARAM = "Lorg/springframework/web/bind/annotation/RequestParam;";
    private static final Map<String, Set<String>> MAPPING_ANNOTATIONS = Map.of(
            "Lorg/springframework/web/bind/annotation/GetMapping;", Set.of("GET"),
            "Lorg/springframework/web/bind/annotation/PostMapping;", Set.of("POST"),
            "Lorg/springframework/web/bind/annotation/PutMapping;", Set.of("PUT"),
            "Lorg/springframework/web/bind/annotation/PatchMapping;", Set.of("PATCH"),
            "Lorg/springframework/web/bind/annotation/DeleteMapping;", Set.of("DELETE"),
            REQUEST_MAPPING, Set.of()
    );
    private static final Map<String, String> JAVA_TYPES = Map.ofEntries(
            Map.entry("java.lang.Boolean", "kotlin.Boolean"),
            Map.entry("java.lang.Byte", "kotlin.Byte"),
            Map.entry("java.lang.Character", "kotlin.Char"),
            Map.entry("java.lang.Double", "kotlin.Double"),
            Map.entry("java.lang.Float", "kotlin.Float"),
            Map.entry("java.lang.Integer", "kotlin.Int"),
            Map.entry("java.lang.Long", "kotlin.Long"),
            Map.entry("java.lang.Short", "kotlin.Short"),
            Map.entry("java.lang.String", "kotlin.String"),
            Map.entry("java.util.Collection", "kotlin.collections.Collection"),
            Map.entry("java.util.List", "kotlin.collections.List"),
            Map.entry("java.util.Set", "kotlin.collections.Set")
    );
    private static final Set<String> RAW_SINGLE_ARG_COLLECTIONS = Set.of(
            "java.util.Collection", "java.util.List", "java.util.Set"
    );
    private static final Set<String> UNSUPPORTED_URL_TYPES = Set.of(
            "java.util.Map", "kotlin.collections.Map", "kotlin.collections.MutableMap",
            "jakarta.servlet.http.Part", "org.springframework.util.MultiValueMap",
            "org.springframework.web.multipart.MultipartFile"
    );
    private static final Pattern REPEATED_SLASHES = Pattern.compile("/+");

    static void write(List<String> inputPaths, String outputPath) throws IOException {
        var classFile = ClassFile.of(
                ClassFile.DebugElementsOption.DROP_DEBUG,
                ClassFile.LineNumbersOption.DROP_LINE_NUMBERS,
                ClassFile.StackMapsOption.DROP_STACK_MAPS
        );
        var files = inputPaths.stream().map(File::new).filter(File::exists)
                .sorted(Comparator.comparing(File::getAbsolutePath)).toList();

        List<Map<String, List<String>>> perInput;
        try {
            perInput = files.parallelStream().map(f -> extractRoutesFromInput(classFile, f)).toList();
        } catch (UncheckedIOException e) {
            throw e.getCause();
        }

        var seenClasses = new HashSet<String>();
        var rows = new TreeSet<String>();
        for (var extracted : perInput) {
            for (var entry : extracted.entrySet()) {
                if (seenClasses.add(entry.getKey())) {
                    rows.addAll(entry.getValue());
                }
            }
        }

        var lines = new ArrayList<String>(rows.size() + 1);
        lines.add(THIM_HEADER);
        lines.addAll(rows);
        var out = Paths.get(outputPath);
        var parent = out.getParent();
        if (parent != null) Files.createDirectories(parent);
        Files.write(out, lines, StandardCharsets.UTF_8);
    }

    private static Map<String, List<String>> extractRoutesFromInput(ClassFile classFile, File input) {
        var extracted = new LinkedHashMap<String, List<String>>();
        try {
            if (input.isDirectory()) {
                var classPaths = new ArrayList<Path>();
                try (var stream = Files.walk(input.toPath())) {
                    stream.filter(Files::isRegularFile)
                            .filter(p -> p.getFileName().toString().endsWith(".class"))
                            .forEach(classPaths::add);
                }
                classPaths.sort(Comparator.comparing(Path::toAbsolutePath));
                for (var p : classPaths) {
                    collectClassRoutes(classFile.parse(p), extracted);
                }
            } else if (input.isFile() && input.getName().endsWith(".jar")) {
                try (var jar = new JarFile(input)) {
                    var entries = jar.stream()
                            .filter(e -> !e.isDirectory() && e.getName().endsWith(".class"))
                            .sorted(Comparator.comparing(java.util.zip.ZipEntry::getName))
                            .toList();
                    for (var e : entries) {
                        try (var in = jar.getInputStream(e)) {
                            collectClassRoutes(classFile.parse(in.readAllBytes()), extracted);
                        }
                    }
                }
            }
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        return extracted;
    }

    private static void collectClassRoutes(ClassModel model, Map<String, List<String>> extracted) {
        var internalName = model.thisClass().asInternalName();
        if (extracted.containsKey(internalName)) return;
        extracted.put(internalName, inspectClassRoutes(model));
    }

    private static List<String> inspectClassRoutes(ClassModel model) {
        List<String> rows = null;
        List<String> classPrefixes = null;
        for (var method : model.methods()) {
            if (method.flags().has(AccessFlag.SYNTHETIC) || method.flags().has(AccessFlag.BRIDGE)) continue;
            var annotationsAttr = method.findAttribute(Attributes.runtimeVisibleAnnotations());
            if (annotationsAttr.isEmpty()) continue;

            List<Param> pathParams = null;
            List<Param> queryParams = null;

            for (var annotation : annotationsAttr.get().annotations()) {
                var descriptor = annotation.className().stringValue();
                var fixedMethods = MAPPING_ANNOTATIONS.get(descriptor);
                if (fixedMethods == null) continue;

                if (classPrefixes == null) classPrefixes = classPrefixes(model);
                if (rows == null) rows = new ArrayList<>();
                var httpMethods = fixedMethods.isEmpty() ? requestMethods(annotation) : fixedMethods;
                var methodPaths = paths(annotation);
                if (pathParams == null) {
                    pathParams = extractParameters(method, PATH_VARIABLE, false);
                    queryParams = extractParameters(method, REQUEST_PARAM, true);
                }
                var methodsField = httpMethods.stream().sorted().reduce((a, b) -> a + "," + b).orElse("");
                var queryField = formatParams(queryParams);

                for (var prefix : classPrefixes) {
                    for (var path : methodPaths) {
                        var pattern = combine(prefix, path);
                        var variables = extractPathVariables(pattern);
                        var matchedPathParams = pathParams.stream()
                                .filter(param -> variables.contains(param.name())).toList();
                        rows.add("route\t" + methodsField + "\t" + pattern + "\t" +
                                formatParams(matchedPathParams) + "\t" + queryField);
                    }
                }
            }
        }
        return rows == null ? List.of() : rows;
    }

    private static List<String> classPrefixes(ClassModel model) {
        var attr = model.findAttribute(Attributes.runtimeVisibleAnnotations());
        if (attr.isEmpty()) return List.of("");
        for (var ann : attr.get().annotations()) {
            if (REQUEST_MAPPING.equals(ann.className().stringValue())) return paths(ann);
        }
        return List.of("");
    }

    private static List<String> paths(Annotation ann) {
        var values = new LinkedHashSet<String>();
        for (var el : ann.elements()) {
            var name = el.name().stringValue();
            if (!name.equals("value") && !name.equals("path")) continue;
            collectStrings(el.value(), values);
        }
        return values.isEmpty() ? List.of("") : List.copyOf(values);
    }

    private static Set<String> requestMethods(Annotation ann) {
        var methods = new TreeSet<String>();
        for (var el : ann.elements()) {
            if (el.name().stringValue().equals("method")) collectEnumNames(el.value(), methods);
        }
        return methods;
    }

    private static void collectStrings(AnnotationValue value, Set<String> out) {
        if (value instanceof AnnotationValue.OfString str) out.add(str.stringValue());
        else if (value instanceof AnnotationValue.OfArray arr) {
            for (var item : arr.values()) collectStrings(item, out);
        }
    }

    private static void collectEnumNames(AnnotationValue value, Set<String> out) {
        if (value instanceof AnnotationValue.OfEnum ev) {
            var name = ev.constantName().stringValue();
            if (!name.isBlank()) out.add(name);
        } else if (value instanceof AnnotationValue.OfArray arr) {
            for (var item : arr.values()) collectEnumNames(item, out);
        }
    }

    private static List<Param> extractParameters(MethodModel method, String annotationDescriptor, boolean query) {
        var paramAnnAttr = method.findAttribute(Attributes.runtimeVisibleParameterAnnotations());
        if (paramAnnAttr.isEmpty()) return List.of();
        var paramAnnotations = paramAnnAttr.get().parameterAnnotations();
        var paramTypes = method.methodTypeSymbol().parameterList();
        var signatureArgs = method.findAttribute(Attributes.signature())
                .map(SignatureAttribute::asMethodSignature)
                .map(MethodSignature::arguments)
                .filter(args -> args.size() == paramTypes.size())
                .orElse(null);
        var paramNames = method.findAttribute(Attributes.methodParameters())
                .map(attr -> attr.parameters().stream().map(info -> info.name().map(n -> n.stringValue()).orElse(null)).toList())
                .orElse(List.of());

        var result = new ArrayList<Param>();
        var count = Math.min(paramAnnotations.size(), paramTypes.size());
        for (var i = 0; i < count; i++) {
            Annotation match = null;
            for (var ann : paramAnnotations.get(i)) {
                if (annotationDescriptor.equals(ann.className().stringValue())) { match = ann; break; }
            }
            if (match == null) continue;
            var explicitName = firstNonBlankString(match, "name", "value");
            var name = explicitName != null ? explicitName : (i < paramNames.size() ? paramNames.get(i) : null);
            if (name == null || name.isBlank()) continue;
            if (query && isSecretQueryName(name)) continue;

            if (signatureArgs != null) {
                var sig = signatureArgs.get(i);
                if (query && isUnsupportedUrlType(sig)) continue;
                result.add(new Param(name, kotlinType(sig)));
            } else {
                var pt = paramTypes.get(i);
                if (query && UNSUPPORTED_URL_TYPES.contains(rawTypeName(pt))) continue;
                result.add(new Param(name, kotlinType(pt)));
            }
        }
        return result;
    }

    private static boolean isUnsupportedUrlType(Signature sig) {
        if (sig instanceof Signature.ClassTypeSig cs) {
            if (UNSUPPORTED_URL_TYPES.contains(rawTypeName(cs))) return true;
            for (var arg : cs.typeArgs()) {
                if (arg instanceof Signature.TypeArg.Bounded b && isUnsupportedUrlType(b.boundType())) return true;
            }
            return false;
        }
        if (sig instanceof Signature.ArrayTypeSig as) return isUnsupportedUrlType(as.componentSignature());
        return false;
    }

    private static String kotlinType(Signature sig) {
        if (sig instanceof Signature.BaseTypeSig bs) return primitiveKotlinType(bs.signatureString());
        if (sig instanceof Signature.ClassTypeSig cs) {
            var raw = rawTypeName(cs);
            var mapped = JAVA_TYPES.getOrDefault(raw, raw);
            var args = cs.typeArgs();
            if (args.isEmpty()) return RAW_SINGLE_ARG_COLLECTIONS.contains(raw) ? mapped + "<*>" : mapped;
            var sb = new StringBuilder(mapped).append('<');
            for (var i = 0; i < args.size(); i++) {
                if (i > 0) sb.append(", ");
                var arg = args.get(i);
                if (arg instanceof Signature.TypeArg.Bounded b) sb.append(kotlinType(b.boundType()));
                else sb.append('*');
            }
            return sb.append('>').toString();
        }
        return "kotlin.Any";
    }

    private static String rawTypeName(Signature.ClassTypeSig cs) {
        var outer = cs.outerType().map(ExternalRoutes::rawTypeName).orElse(null);
        return outer != null ? outer + "." + cs.className().replace('$', '.') : rawTypeName(cs.classDesc());
    }

    private static String firstNonBlankString(Annotation ann, String first, String second) {
        for (var el : ann.elements()) {
            var n = el.name().stringValue();
            if (!n.equals(first) && !n.equals(second)) continue;
            if (el.value() instanceof AnnotationValue.OfString str && !str.stringValue().isBlank()) return str.stringValue();
        }
        return null;
    }

    private static String kotlinType(ClassDesc desc) {
        if (desc.isPrimitive()) return primitiveKotlinType(desc.descriptorString());
        var raw = rawTypeName(desc);
        var mapped = JAVA_TYPES.getOrDefault(raw, raw);
        return RAW_SINGLE_ARG_COLLECTIONS.contains(raw) ? mapped + "<*>" : mapped;
    }

    private static String primitiveKotlinType(String d) {
        return switch (d) {
            case "Z" -> "kotlin.Boolean"; case "B" -> "kotlin.Byte"; case "C" -> "kotlin.Char";
            case "D" -> "kotlin.Double"; case "F" -> "kotlin.Float"; case "I" -> "kotlin.Int";
            case "J" -> "kotlin.Long"; case "S" -> "kotlin.Short"; default -> "kotlin.Any";
        };
    }

    private static String rawTypeName(ClassDesc desc) {
        if (desc.isArray()) return "kotlin.Any";
        var d = desc.descriptorString();
        return (d.startsWith("L") && d.endsWith(";")) ? d.substring(1, d.length() - 1).replace('/', '.').replace('$', '.') : "kotlin.Any";
    }

    private static boolean isSecretQueryName(String name) {
        var n = name.toLowerCase(Locale.ROOT);
        return n.equals("password") || n.equals("passwd") || n.equals("pwd") || n.equals("secret") || n.endsWith("password");
    }

    private static String combine(String prefix, String path) {
        var j = REPEATED_SLASHES.matcher("/" + trimSlashes(prefix) + "/" + trimSlashes(path)).replaceAll("/");
        return j.length() > 1 && j.endsWith("/") ? j.substring(0, j.length() - 1) : j;
    }

    private static String trimSlashes(String v) {
        int s = 0, e = v.length();
        while (s < e && v.charAt(s) == '/') s++;
        while (e > s && v.charAt(e - 1) == '/') e--;
        return v.substring(s, e);
    }

    private static Set<String> extractPathVariables(String pattern) {
        var vars = new HashSet<String>();
        for (var seg : pattern.split("/")) {
            if (seg.startsWith("{") && seg.endsWith("}") && seg.length() > 2) {
                var inner = seg.substring(1, seg.length() - 1);
                var c = inner.indexOf(':');
                var name = c >= 0 ? inner.substring(0, c) : inner;
                if (name.startsWith("*")) name = name.substring(1);
                if (!name.isEmpty()) vars.add(name);
            }
        }
        return vars;
    }

    private static String formatParams(List<Param> params) {
        if (params.isEmpty()) return "";
        var sb = new StringBuilder();
        for (var i = 0; i < params.size(); i++) {
            if (i > 0) sb.append(',');
            sb.append(params.get(i).name()).append('=').append(params.get(i).type());
        }
        return sb.toString();
    }

    private record Param(String name, String type) {}
}
