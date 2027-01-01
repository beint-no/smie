import java.io.DataOutputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.lang.classfile.Annotation;
import java.lang.classfile.AttributedElement;
import java.lang.classfile.Attributes;
import java.lang.classfile.ClassFile;
import java.lang.classfile.ClassModel;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.DigestOutputStream;
import java.security.MessageDigest;
import java.util.Comparator;
import java.util.HexFormat;
import java.util.List;
import java.util.function.Predicate;
import java.util.stream.Stream;

/** Keeps a module's Java classes while nothing the Java compiler reads has changed, for example when only a Kotlin body did. */
final class SmieJavaClasses {
    private SmieJavaClasses() {}

    /** Fills state/java, by calling the compiler unless the classes there come from the same input. */
    static boolean compile(Path state, String settings, List<String> sources, List<SmieWorker.Diag> diags,
                           Predicate<String> compiler) throws Exception {
        Path classes = state.resolve("java"), keyFile = state.resolve("java.key");
        String key = key(settings, sources, state.resolve("classes"));
        if (Files.isDirectory(classes) && Files.exists(keyFile) && Files.readString(keyFile).equals(key)) return true;

        Files.deleteIfExists(keyFile);
        if (Files.exists(classes)) {
            try (Stream<Path> files = Files.walk(classes)) {
                for (Path p : files.sorted(Comparator.reverseOrder()).toList()) Files.delete(p);
            }
        }
        Files.createDirectories(classes);
        int before = diags.size();
        if (!compiler.test(classes.toString())) return false;
        // Warnings have to appear in every build, so only a silent compilation is reused.
        if (diags.size() == before) Files.writeString(keyFile, key);
        return true;
    }

    private static String key(String settings, List<String> sources, Path kotlinClasses) throws Exception {
        MessageDigest digest = MessageDigest.getInstance("SHA-256");
        try (DataOutputStream out = new DataOutputStream(new java.io.BufferedOutputStream(
                new DigestOutputStream(OutputStream.nullOutputStream(), digest), 1 << 16))) {
            text(out, settings);
            for (String source : sources.stream().sorted().toList()) {
                byte[] content = Files.readAllBytes(Path.of(source));
                text(out, source);
                out.writeInt(content.length);
                out.write(content);
            }
            List<Path> files;
            try (Stream<Path> walk = Files.walk(kotlinClasses)) {
                files = walk.filter(p -> p.toString().endsWith(".class")).sorted().toList();
            }
            // Parsing is the slow part, so classes are read in parallel and written in order.
            for (byte[] signature : files.parallelStream().map(SmieJavaClasses::signature).toList()) out.write(signature);
        }
        return HexFormat.of().formatHex(digest.digest());
    }

    /** Everything but code, Kotlin's own metadata, and what the compiler generated for itself, such as lambda bodies. */
    private static byte[] signature(Path file) {
        var bytes = new java.io.ByteArrayOutputStream();
        try (DataOutputStream out = new DataOutputStream(bytes)) {
            ClassModel c = ClassFile.of().parse(file);
            text(out, c.thisClass().asInternalName());
            out.writeInt(c.flags().flagsMask());
            text(out, c.superclass().map(s -> s.asInternalName()).orElse(""));
            text(out, c.interfaces().stream().map(i -> i.asInternalName()).toList().toString());
            attributes(out, c);
            text(out, c.findAttribute(Attributes.innerClasses()).map(a -> a.classes().stream().map(i ->
                    i.innerClass().asInternalName() + " " + i.outerClass().map(o -> o.asInternalName()) + " "
                            + i.innerName().map(n -> n.stringValue()) + " " + i.flagsMask()).toList().toString()).orElse(""));
            text(out, c.findAttribute(Attributes.permittedSubclasses()).map(a ->
                    a.permittedSubclasses().stream().map(s -> s.asInternalName()).toList().toString()).orElse(""));
            text(out, c.findAttribute(Attributes.record()).map(a -> a.components().stream().map(r ->
                    r.name().stringValue() + " " + r.descriptor().stringValue()).toList().toString()).orElse(""));
            for (var f : c.fields()) {
                if ((f.flags().flagsMask() & ClassFile.ACC_SYNTHETIC) != 0) continue;
                text(out, "field " + f.fieldName().stringValue() + " " + f.fieldType().stringValue());
                out.writeInt(f.flags().flagsMask());
                text(out, f.findAttribute(Attributes.constantValue()).map(v ->
                        v.constant().constantValue().getClass() + " " + v.constant().constantValue()).orElse(""));
                attributes(out, f);
            }
            for (var m : c.methods()) {
                if ((m.flags().flagsMask() & ClassFile.ACC_SYNTHETIC) != 0) continue;
                text(out, "method " + m.methodName().stringValue() + m.methodType().stringValue());
                out.writeInt(m.flags().flagsMask());
                text(out, m.findAttribute(Attributes.exceptions()).map(e ->
                        e.exceptions().stream().map(x -> x.asInternalName()).toList().toString()).orElse(""));
                text(out, m.findAttribute(Attributes.annotationDefault()).map(d -> d.defaultValue().toString()).orElse(""));
                attributes(out, m);
            }
        } catch (IOException e) {
            throw new java.io.UncheckedIOException(e);
        }
        return bytes.toByteArray();
    }

    private static void attributes(DataOutputStream out, AttributedElement element) throws IOException {
        text(out, element.findAttribute(Attributes.signature()).map(s -> s.signature().stringValue()).orElse(""));
        out.writeBoolean(element.findAttribute(Attributes.deprecated()).isPresent());
        var visible = element.findAttribute(Attributes.runtimeVisibleAnnotations()).map(a -> a.annotations()).orElse(List.of());
        var invisible = element.findAttribute(Attributes.runtimeInvisibleAnnotations()).map(a -> a.annotations()).orElse(List.of());
        for (List<Annotation> annotations : List.of(visible, invisible)) {
            for (Annotation a : annotations) {
                if (!a.className().stringValue().startsWith("Lkotlin/Metadata;")) text(out, a.toString());
            }
            text(out, "");
        }
    }

    private static void text(DataOutputStream out, String s) throws IOException {
        byte[] bytes = s.getBytes(StandardCharsets.UTF_8);
        out.writeInt(bytes.length);
        out.write(bytes);
    }
}
