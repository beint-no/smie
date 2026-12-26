package no.beint.thim.compiler;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.MethodSource;
import org.junit.jupiter.params.provider.Arguments;
import com.google.devtools.ksp.impl.KotlinSymbolProcessing;
import com.google.devtools.ksp.processing.KSPJvmConfig;
import com.google.devtools.ksp.processing.KSPLogger;
import com.google.devtools.ksp.symbol.KSNode;
import java.io.File;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.stream.Stream;
import static org.junit.jupiter.api.Assertions.*;

class CompilationErrorsTest {
    @TempDir Path directory;

    static Stream<Arguments> invalidComponents() {
        return Stream.of(
            Arguments.of("wrong-props", "<button th:component=\"ui:button\" th:props=\"sample.ButtonProps\" th:text=\"${label}\"/>", "<ui:button th:props=\"${title}\"/>", "THIM-COMPONENT-PROPS-TYPE"),
            Arguments.of("nullable-props", "<button th:component=\"ui:button\" th:props=\"sample.ButtonProps\" th:text=\"${label}\"/>", "<ui:button th:props=\"${nullableButton}\"/>", "THIM-COMPONENT-PROPS-TYPE"),
            Arguments.of("definition-scope", "<button th:component=\"ui:button\" th:props=\"sample.ButtonProps\" th:text=\"${title}\"/>", "<ui:button th:props=\"${button}\"/>", "THIM-PROPERTY-UNKNOWN"),
            Arguments.of("caller-scope", "<button th:component=\"ui:button\" th:props=\"sample.ButtonProps\"><th:block th:slot=\"default\"/></button>", "<ui:button th:props=\"${button}\"><span th:text=\"${label}\"/></ui:button>", "THIM-PROPERTY-UNKNOWN"),
            Arguments.of("no-props-leak", "<button th:component=\"ui:button\" th:text=\"${title}\"/>", "<ui:button/>", "THIM-COMPONENT-SCOPE"),
            Arguments.of("boolean-type", "<button th:component=\"ui:button\" th:props=\"sample.ButtonProps\" th:disabled=\"${label}\"/>", "<ui:button th:props=\"${button}\"/>", "THIM-BOOLEAN"),
            Arguments.of("unsafe-url", "<a th:component=\"ui:button\" th:props=\"sample.ButtonProps\" th:href=\"${label}\"/>", "<ui:button th:props=\"${button}\"/>", "THIM-URL"),
            Arguments.of("unsafe-html", "<div th:component=\"ui:button\" th:props=\"sample.ButtonProps\" th:utext=\"${label}\"/>", "<ui:button th:props=\"${button}\"/>", "THIM-RAW-HTML-TYPE"),
            Arguments.of("missing-props-class", "<button th:component=\"ui:button\" th:props=\"sample.Missing\"/>", "<ui:button th:props=\"${button}\"/>", "THIM-COMPONENT-PROPS-TYPE"),
            Arguments.of("switch-missing", "<b th:component=\"ui:mark\"/>", "<ui:mark/><th:block th:switch=\"${kind}\"><i th:case=\"A\"/></th:block>", "THIM-SWITCH-EXHAUSTIVE"),
            Arguments.of("switch-unknown", "<b th:component=\"ui:mark\"/>", "<ui:mark/><th:block th:switch=\"${kind}\"><i th:case=\"A\"/><i th:case=\"B, C\"/></th:block>", "THIM-SWITCH-CASE"),
            Arguments.of("switch-repeated", "<b th:component=\"ui:mark\"/>", "<ui:mark/><th:block th:switch=\"${kind}\"><i th:case=\"A, B\"/><i th:case=\"B\"/></th:block>", "THIM-SWITCH-CASE"),
            Arguments.of("switch-other-child", "<b th:component=\"ui:mark\"/>", "<ui:mark/><th:block th:switch=\"${kind}\"><i th:case=\"A, B\"/><i/></th:block>", "THIM-SWITCH-CASE"),
            Arguments.of("switch-not-enum", "<b th:component=\"ui:mark\"/>", "<ui:mark/><th:block th:switch=\"${title}\"><i th:case=\"A, B\"/></th:block>", "THIM-SWITCH-TYPE"),
            Arguments.of("switch-nullable", "<b th:component=\"ui:mark\"/>", "<ui:mark/><th:block th:switch=\"${nullableKind}\"><i th:case=\"A, B\"/></th:block>", "THIM-SWITCH-TYPE"),
            Arguments.of("switch-text", "<b th:component=\"ui:mark\"/>", "<ui:mark/><b th:switch=\"${kind}\" th:text=\"${title}\"><i th:case=\"A, B\"/></b>", "THIM-SWITCH-CONFLICT"),
            Arguments.of("case-outside-switch", "<b th:component=\"ui:mark\"/>", "<ui:mark/><i th:case=\"A\"/>", "THIM-SWITCH-CASE"),
            Arguments.of("this-without-props", "<b th:component=\"ui:mark\" th:text=\"${this}\"/>", "<ui:mark/>", "THIM-COMPONENT-SCOPE")
        );
    }

    @ParameterizedTest @MethodSource("invalidComponents")
    void invalidCompositionIsAnError(String name, String definition, String call, String diagnostic) throws Exception {
        var errors = compile(fixture(name, definition, call));
        assertTrue(errors.contains(diagnostic), errors);
        assertTrue(errors.contains("home.html:") || errors.contains("ui/components.html:"), errors);
    }

    @Test void javaRecordPropsCompileWithoutAComponentRuntime() throws Exception {
        var project = fixture("valid", "<button th:component=\"ui:button\" th:props=\"sample.ButtonProps\" th:disabled=\"${disabled}\"><span th:text=\"${label}\"/><th:block th:slot=\"default\"/></button>",
                "<ui:button th:props=\"${button}\"><span th:text=\"${title}\"/></ui:button>");
        assertEquals("", compile(project));
        var code = homePageRenderer(project);
        assertTrue(code.contains("model.button()"), code);
        assertTrue(code.contains("model.title()"), code);
        assertFalse(code.contains("ComponentBinding"), code);
        assertFalse(code.contains("reflect"), code);
    }

    @Test void iconFilesAreComponents() throws Exception {
        var project = fixture("icons", "<b th:component=\"ui:mark\"/>", "<ui:mark/><ui:icon-check/><ui:icon th:props=\"${icon}\"/>");
        write(project.resolve("src/main/java/sample/HomePage.java"), "package sample; public record HomePage(String title, Icon icon) {}\n");
        for (var icon : new String[]{"check", "arrow-up"}) {
            write(project.resolve("src/main/resources/templates/icons/" + icon + ".svg"), "<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 8 8\"><path d=\"M0 0h8v8z\"/></svg>\n");
        }
        assertEquals("", compile(project));
        assertTrue(homePageRenderer(project).contains("case ARROW_UP ->"), homePageRenderer(project));
    }

    @Test void iconFilesNeedPlainNamesAndOneSvgElement() throws Exception {
        var project = fixture("icon-name", "<b th:component=\"ui:mark\"/>", "<ui:mark/>");
        write(project.resolve("src/main/resources/templates/icons/Arrow_Up.svg"), "<svg viewBox=\"0 0 8 8\"/>\n");
        assertTrue(compile(project).contains("icons/Arrow_Up.svg:1:1 THIM-ICON-NAME"));
        project = fixture("icon-file", "<b th:component=\"ui:mark\"/>", "<ui:mark/>");
        write(project.resolve("src/main/resources/templates/icons/arrow.svg"), "<svg viewBox=\"0 0 8 8\"/><svg viewBox=\"0 0 8 8\"/>\n");
        assertTrue(compile(project).contains("icons/arrow.svg:1:1 THIM-ICON-FILE"));
    }

    @Test void internalKotlinPropertiesAreNamedInTheError() throws Exception {
        var project = directory.resolve("internal-property");
        write(project.resolve("src/main/kotlin/sample/HomePage.kt"), "package sample\nclass HomePage(internal val secret: String)\n");
        write(project.resolve("src/main/resources/templates/home.html"), "<p th:text=\"${secret}\"></p>\n");
        var errors = compile(project);
        assertTrue(errors.contains("THIM-PROPERTY-INTERNAL") && errors.contains("secret"), errors);
    }

    @Test void privateKotlinPropertiesAreNotSuggested() throws Exception {
        var project = directory.resolve("private-property");
        write(project.resolve("src/main/kotlin/sample/HomePage.kt"), "package sample\nclass HomePage(private val secret: String, val visible: String)\n");
        write(project.resolve("src/main/resources/templates/home.html"), "<p th:text=\"${secret}\"></p>\n");
        var errors = compile(project);
        assertTrue(errors.contains("THIM-PROPERTY-UNKNOWN"), errors);
        assertFalse(errors.contains("did you mean 'secret'"), errors);
    }

    @Test void valuelessThDirectivesFailWithSourceLocation() throws Exception {
        var cases = List.of(
            "<div th:if>Secret</div>",
            "<p th:text>Placeholder</p>",
            "<button th:disabled>Save</button>",
            "<div th:class>Box</div>",
            "<select th:field></select>"
        );
        for (int i = 0; i < cases.size(); i++) {
            var project = directory.resolve("valueless-" + i);
            write(project.resolve("src/main/java/sample/HomePage.java"), "package sample; public record HomePage(String title) {}\n");
            write(project.resolve("src/main/resources/templates/home.html"), cases.get(i) + "\n");
            var errors = compile(project);
            assertTrue(errors.contains("home.html:1:") && errors.contains("THIM-ATTRIBUTE-EXPRESSION"),
                    "case " + cases.get(i) + ": " + errors);
        }
    }

    @Test void srcdocXlinkHrefAndRawTextErrorsAreRejected() throws Exception {
        var srcdoc = directory.resolve("unsafe-srcdoc");
        write(srcdoc.resolve("src/main/java/sample/HomePage.java"), "package sample; public record HomePage(String html) {}\n");
        write(srcdoc.resolve("src/main/resources/templates/home.html"), "<iframe th:srcdoc=\"${html}\"></iframe>\n");
        var srcdocErrors = compile(srcdoc);
        assertTrue(srcdocErrors.contains("THIM-CONTEXT-UNSUPPORTED"), srcdocErrors);

        var xlink = directory.resolve("unsafe-xlink-href");
        write(xlink.resolve("src/main/java/sample/HomePage.java"), "package sample; public record HomePage(String target) {}\n");
        write(xlink.resolve("src/main/resources/templates/home.html"), "<svg><a th:xlink:href=\"${target}\"></a></svg>\n");
        var xlinkErrors = compile(xlink);
        assertTrue(xlinkErrors.contains("THIM-URL-TYPE"), xlinkErrors);

        var trustedXlink = directory.resolve("trusted-xlink-href");
        write(trustedXlink.resolve("src/main/java/sample/HomePage.java"),
                "package sample; import no.beint.thim.TrustedUrl; public record HomePage(TrustedUrl target) {}\n");
        write(trustedXlink.resolve("src/main/resources/templates/home.html"), "<svg><a th:xlink:href=\"${target}\"></a></svg>\n");
        assertEquals("", compile(trustedXlink));

        var scriptErrors = directory.resolve("unsafe-script-errors");
        write(scriptErrors.resolve("src/main/java/sample/HomePage.java"),
                "package sample; import no.beint.thim.FormErrors; public record HomePage(Form form, FormErrors errors) { public record Form(String email) {} }\n");
        write(scriptErrors.resolve("src/main/resources/templates/home.html"),
                "<form th:object=\"${form}\"><script type=\"application/json\" th:errors=\"*{email}\"></script></form>\n");
        var rawErrors = compile(scriptErrors);
        assertTrue(rawErrors.contains("THIM-CONTEXT-UNSUPPORTED"), rawErrors);
    }

    private Path fixture(String name, String definition, String call) throws Exception {
        var project = directory.resolve(name);
        write(project.resolve("src/main/java/sample/HomePage.java"), "package sample; public record HomePage(ButtonProps button, @org.jetbrains.annotations.Nullable ButtonProps nullableButton, String title, Kind kind, @org.jetbrains.annotations.Nullable Kind nullableKind) {}\n");
        write(project.resolve("src/main/java/sample/Kind.java"), "package sample; public enum Kind { A, B }\n");
        write(project.resolve("src/main/java/sample/ButtonProps.java"), "package sample; public record ButtonProps(String label, boolean disabled) {}\n");
        write(project.resolve("src/main/java/org/jetbrains/annotations/Nullable.java"), "package org.jetbrains.annotations; @java.lang.annotation.Target({java.lang.annotation.ElementType.TYPE_USE, java.lang.annotation.ElementType.PARAMETER}) public @interface Nullable {}\n");
        write(project.resolve("src/main/resources/templates/home.html"), "<html><body th:title=\"#{home.title}\"><span th:text=\"${title}\"/>" + call + "</body></html>");
        write(project.resolve("src/main/resources/templates/ui/components.html"), definition);
        write(project.resolve("src/main/resources/i18n/en/home.yaml"), "title: Home\n");
        return project;
    }

    /** Runs the processor the way a build does and returns its errors, one per line. */
    private static String compile(Path project) throws Exception {
        var out = project.resolve("out");
        for (var name : List.of("caches", "classes", "kotlin", "java", "resources")) Files.createDirectories(out.resolve(name));
        var resources = project.resolve("src/main/resources");
        var config = new KSPJvmConfig.Builder();
        config.setModuleName("sample");
        config.setSourceRoots(existing(project.resolve("src/main/kotlin")));
        config.setJavaSourceRoots(existing(project.resolve("src/main/java")));
        config.setLibraries(Stream.of(System.getProperty("java.class.path").split(File.pathSeparator)).map(File::new).toList());
        config.setJdkHome(new File(System.getProperty("java.home")));
        config.setJvmTarget("27");
        config.setLanguageVersion("2.5");
        config.setApiVersion("2.5");
        config.setProjectBaseDir(project.toFile());
        config.setOutputBaseDir(out.toFile());
        config.setCachesDir(out.resolve("caches").toFile());
        config.setClassOutputDir(out.resolve("classes").toFile());
        config.setKotlinOutputDir(out.resolve("kotlin").toFile());
        config.setJavaOutputDir(out.resolve("java").toFile());
        config.setResourceOutputDir(out.resolve("resources").toFile());
        config.setProcessorOptions(Map.of(
                "thim.templates", resources.resolve("templates").toString(),
                "thim.messages", resources.resolve("i18n").toString(),
                "thim.package", "sample.generated",
                "thim.registry", "ThimTemplates",
                "thim.modelPackages", "sample",
                "thim.generateMessages", "false",
                "thim.strictModels", "false"));
        var errors = new ArrayList<String>();
        var logger = new KSPLogger() {
            @Override public void logging(String message, KSNode symbol) {}
            @Override public void info(String message, KSNode symbol) {}
            @Override public void warn(String message, KSNode symbol) {}
            @Override public void error(String message, KSNode symbol) { errors.add(message); }
            @Override public void exception(Throwable e) { errors.add(e.toString()); }
        };
        var exit = new KotlinSymbolProcessing(config.build(), List.of(new ThimProcessorProvider()), logger).execute();
        assertEquals(errors.isEmpty(), exit == KotlinSymbolProcessing.ExitCode.OK, errors.toString());
        return String.join("\n", errors);
    }

    private static List<File> existing(Path directory) {
        return Files.isDirectory(directory) ? List.of(directory.toFile()) : List.of();
    }

    private static String homePageRenderer(Path project) throws Exception {
        try (var files = Files.walk(project.resolve("out/java"))) {
            return Files.readString(files.filter(p -> p.toString().endsWith("Part" + Math.floorMod("sample.HomePage".hashCode(), 32) + ".java")).findFirst().orElseThrow());
        }
    }

    private void write(Path path, String source) throws Exception { Files.createDirectories(path.getParent()); Files.writeString(path, source); }
}
