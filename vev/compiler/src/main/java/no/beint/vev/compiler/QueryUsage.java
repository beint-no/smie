package no.beint.vev.compiler;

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

/** Finds generated queries that no compiled class calls. */
final class QueryUsage {
    private QueryUsage() {}

    private static final Pattern VEV_NAME = Pattern.compile("^--\\s*(?:vev\\.)?name:\\s*([A-Za-z_][A-Za-z0-9_]*)", Pattern.MULTILINE);

    static String verify(List<String> inputPaths, String queriesDir, String pkg, String cls, String projectDir) throws IOException {
        String facade = pkg.replace('.', '/') + "/" + cls;
        String facadeInnerPrefix = facade + "$";
        ClassFile cf = ClassFile.of();
        Set<String> declared = new TreeSet<>();
        Set<String> called = new TreeSet<>();

        for (String inPath : inputPaths) {
            File f = new File(inPath);
            if (!f.exists()) continue;
            if (f.isFile() && f.getName().endsWith(".jar")) {
                try (var jar = new JarFile(f)) {
                    var entries = jar.stream().filter(e -> !e.isDirectory() && e.getName().endsWith(".class")).toList();
                    for (var e : entries) {
                        String name = e.getName().substring(0, e.getName().length() - ".class".length());
                        try (var in = jar.getInputStream(e)) {
                            scanVevClass(cf.parse(in.readAllBytes()), name, facade, facadeInnerPrefix, declared, called);
                        }
                    }
                }
            } else if (f.isDirectory()) {
                Path root = f.toPath();
                try (var walk = Files.walk(root)) {
                    for (Path p : (Iterable<Path>) walk.filter(x -> x.toString().endsWith(".class"))::iterator) {
                        String rel = root.relativize(p).toString().replace('\\', '/');
                        String name = rel.substring(0, rel.length() - ".class".length());
                        scanVevClass(cf.parse(p), name, facade, facadeInnerPrefix, declared, called);
                    }
                }
            }
        }

        List<String> unused = declared.stream().filter(n -> !called.contains(n)).toList();
        if (unused.isEmpty()) return null;

        Map<String, String> sqlFiles = new TreeMap<>();
        Path qDir = Paths.get(queriesDir);
        Path pDir = Paths.get(projectDir);
        if (Files.isDirectory(qDir)) {
            try (var walk = Files.walk(qDir)) {
                for (Path p : (Iterable<Path>) walk.filter(x -> x.toString().endsWith(".sql"))::iterator) {
                    var m = VEV_NAME.matcher(Files.readString(p));
                    if (m.find()) sqlFiles.put(m.group(1), pDir.relativize(p).toString().replace('\\', '/'));
                }
            }
        }
        StringBuilder sb = new StringBuilder("Vev generated queries never called:\n");
        for (String n : unused) {
            sb.append("  ").append(sqlFiles.getOrDefault(n, n)).append(" (").append(cls).append('.').append(n).append(")\n");
        }
        return sb.toString();
    }

    private static void scanVevClass(ClassModel model, String name, String facade, String facadeInnerPrefix, Set<String> declared, Set<String> called) {
        if (name.equals(facade)) {
            for (var m : model.methods()) {
                String mn = m.methodName().stringValue();
                if (m.flags().has(AccessFlag.STATIC) && !m.flags().has(AccessFlag.SYNTHETIC) && !mn.startsWith("<") && !mn.contains("$")) {
                    declared.add(mn);
                }
            }
        } else if (!name.startsWith(facadeInnerPrefix)) {
            for (var entry : model.constantPool()) {
                if ((entry instanceof MethodRefEntry || entry instanceof InterfaceMethodRefEntry)
                        && ((MemberRefEntry) entry).owner().asInternalName().equals(facade)) {
                    called.add(((MemberRefEntry) entry).name().stringValue());
                }
            }
        }
    }
}
