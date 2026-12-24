package sample
import no.beint.vev.Db
import sample.sql.Queries
class Service(private val db: Db) {
    fun goodRead(id: Int): String? = db.read { tx ->
        guardedTrack()
        Queries.find(tx, id)?.name
    }
    fun goodIndependent() { db.read { db.writeNew { } } }
    fun goodAfterCommitHttp() {
        db.write {
            db.afterCommit { callExternalHttp() }
        }
    }
    private fun callExternalHttp() {
        val client = java.net.http.HttpClient.newHttpClient()
        val req = java.net.http.HttpRequest.newBuilder(java.net.URI.create("https://example.invalid")).build()
        client.send(req, java.net.http.HttpResponse.BodyHandlers.discarding())
    }
    private fun guardedTrack() {
        if (!db.inWriteTransaction()) return
        db.beforeCommit { db.write { } }
    }
}
