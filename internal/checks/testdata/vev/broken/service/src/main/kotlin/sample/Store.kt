package sample
import no.beint.vev.ReadScope
import no.beint.vev.WriteScope
import sample.sql.Queries
fun name(tx: ReadScope, id: Int): String? = Queries.find(tx, id)?.name
fun renameAll(tx: WriteScope, ids: List<Int>) = ids.forEach { Queries.rename(tx, "x", it) }
internal val export: (ReadScope, java.util.function.Consumer<sample.sql.ExportRow>) -> Unit = Queries::export
