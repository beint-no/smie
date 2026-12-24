package no.beint.riss.compiler

import com.google.devtools.ksp.processing.CodeGenerator
import com.google.devtools.ksp.processing.Dependencies
import java.nio.charset.StandardCharsets

internal class SpecEmitter(
    private val codeGenerator: CodeGenerator,
    private val generatedPackage: String,
    private val registryName: String,
) {
    fun emit(assembled: AssembledDocument, agents: List<ScannedOperation>) {
        val (document, files, specName, globals) = assembled
        val dependencies = Dependencies(aggregating = true, *files.toTypedArray())
        codeGenerator.createNewFile(dependencies, generatedPackage, "$registryName.agents", "json").use {
            it.write(AgentsApiWriter.write(document, globals, agents))
        }
        codeGenerator.createNewFile(
            dependencies = dependencies,
            packageName = generatedPackage,
            fileName = registryName,
            extensionName = "java",
        ).bufferedWriter(StandardCharsets.UTF_8).use { output ->
            output.appendLine("package $generatedPackage;")
            output.appendLine()
            output.appendLine("import java.io.IOException;")
            output.appendLine("import java.io.InputStream;")
            output.appendLine("import java.io.UncheckedIOException;")
            output.appendLine("import no.beint.riss.SpecSet;")
            output.appendLine()
            output.appendLine("public final class $registryName implements SpecSet {")
            output.appendLine()
            output.appendLine("    @Override")
            output.appendLine("    public String name() {")
            output.appendLine("        return \"$specName\";")
            output.appendLine("    }")
            output.appendLine()
            output.appendLine("    @Override")
            output.appendLine("    public byte[] agentsJson() {")
            output.appendLine("        try (InputStream in = $registryName.class.getResourceAsStream(\"$registryName.agents.json\")) {")
            output.appendLine("            if (in == null) throw new IllegalStateException(\"Missing $registryName.agents.json\");")
            output.appendLine("            return in.readAllBytes();")
            output.appendLine("        } catch (IOException exception) {")
            output.appendLine("            throw new UncheckedIOException(exception);")
            output.appendLine("        }")
            output.appendLine("    }")
            output.appendLine("}")
        }
        codeGenerator.createNewFileByPath(
            dependencies = dependencies,
            path = "META-INF/services/no.beint.riss.SpecSet",
            extensionName = "",
        ).bufferedWriter(StandardCharsets.UTF_8).use { output ->
            output.appendLine("$generatedPackage.$registryName")
        }
    }
}
