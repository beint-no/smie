package no.beint.thim.compiler;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.UUID;

import static org.junit.jupiter.api.Assertions.*;

class BuildChecksTest {
    @TempDir Path directory;

    @Test
    void urlProtocolSlashesDoNotHideCssClassesLaterOnTheSameLine() throws Exception {
        var css = directory.resolve("src/main/resources/static/app.css");
        var html = directory.resolve("src/main/resources/templates/home.html");
        Files.createDirectories(css.getParent());
        Files.createDirectories(html.getParent());
        Files.writeString(css, ".hero-card { color: black; }\n", StandardCharsets.UTF_8);
        Files.writeString(html, "<p>See https://example.com</p><div class=\"hero-card\">Hi</div>\n", StandardCharsets.UTF_8);

        var spec = String.join("\t",
                "app", ".", "true", "true", "true", "true",
                "", "", "", "",
                css.toString(), "", html.toString());
        var failure = BuildChecks.verifyCssUsage(
                directory.toString(),
                List.of(css.toString()),
                List.of(html.toString()),
                List.of(spec));
        assertNull(failure, String.valueOf(failure));
    }

    @Test
    void externalRoutesWriteHandlesBareRelativeFilename() throws Exception {
        var bareName = "thim-external-routes-test-" + UUID.randomUUID() + ".txt";
        var path = Path.of(bareName);
        try {
            ExternalRoutes.write(List.of(), bareName);
            assertEquals(List.of("thim-external-routes\t1"), Files.readAllLines(path, StandardCharsets.UTF_8));
        } finally {
            Files.deleteIfExists(path);
        }
    }
}
