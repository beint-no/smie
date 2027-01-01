package sample
import no.beint.vev.Db
import sample.sql.Queries
class Service(private val db: Db) {
    fun badRead(id: Int): String? = db.read { tx ->
        helperWrite()
        Queries.find(tx, id)?.name
    }
    fun helperWrite() { db.write { } }
    fun badIsolation() { db.read { db.readRepeatable { } } }
    fun badIsolated() { db.write { db.writeIsolated { } } }
    fun badEscaped() { db.write { tx -> db.afterCommit { Queries.find(tx, 1) } } }
    fun badTenantSwitch() { db.write(1) { db.read(2) { } } }
    fun badExternalIo() {
        db.write { callExternalHttp() }
    }
    fun badExternalIoInWriteNew() {
        db.writeNew { callExternalHttp() }
    }
    private fun callExternalHttp() {
        val client = java.net.http.HttpClient.newHttpClient()
        val req = java.net.http.HttpRequest.newBuilder(java.net.URI.create("https://example.invalid")).build()
        client.send(req, java.net.http.HttpResponse.BodyHandlers.discarding())
    }
    fun safeGuard() {
        db.read { guardedTrack() }
    }
    private fun guardedTrack() {
        if (!db.inWriteTransaction()) return
        db.beforeCommit { db.write { } }
    }
}
