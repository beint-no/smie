package sample
import no.beint.vev.ReadScope
fun alpha(tx: ReadScope, id: Int): String? = sample.first.Queries.findAlpha(tx, id)?.name
