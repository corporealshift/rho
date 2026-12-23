package com.rho.client.ui

import com.rho.client.net.AskRequest
import com.rho.client.net.DaemonClient
import com.rho.client.net.FakeDaemon
import com.rho.client.net.Incoming
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.filterNotNull
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.JsonPrimitive
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test

/**
 * The question path end to end (issue 207): the coordinator RhoViewModel
 * delegates to, over a real socket to a fake daemon. PromptAnswersTest tests
 * the store and AskSheetTest the sheet with `waiting` passed by hand; neither
 * would notice if answerQuestion dropped the answer again or sendAnswers
 * stopped closing the popup.
 */
class PromptCoordinatorTest {

    private lateinit var daemon: FakeDaemon

    @Before
    fun start() {
        daemon = FakeDaemon()
        daemon.start()
    }

    @After
    fun stop() = daemon.stop()

    private fun askJson(rpcId: String, requestId: String) =
        """{"jsonrpc":"2.0","id":"$rpcId","method":"rho.rpc.ui.ask",
            "params":{"request_id":"$requestId","session_id":"S1","question":"which design?",
            "choices":["the simple one","the fast one"]}}"""

    /** Pushes come in through a pump like RhoViewModel's, not called by hand. */
    private fun CoroutineScope.pump(c: DaemonClient, coord: PromptCoordinator): Job = launch {
        c.incoming.collect { msg ->
            when (msg) {
                is Incoming.Ask -> coord.onAsk(c, msg.value)
                is Incoming.Permission -> coord.onPermission(c, msg.value)
                else -> Unit
            }
        }
    }

    /** The pump collects on another thread, so give it a moment before pushing. */
    private suspend fun settled() = delay(200)

    private suspend fun awaitReceived(match: (String) -> Boolean): String? {
        repeat(100) {
            daemon.received.firstOrNull(match)?.let { return it }
            delay(50)
        }
        return null
    }

    /**
     * Issue 207 proper. An answer given with no connection used to vanish and
     * the popup sat there doing nothing. It must stay pending, go on the next
     * connection under the request's id, and close only once the daemon has it.
     */
    @Test
    fun `an answer given with no connection reaches the daemon on the next one`() = runBlocking {
        val scope = CoroutineScope(coroutineContext + Job())
        var client: DaemonClient? = null
        var nudges = 0
        val coord = PromptCoordinator(scope, connection = { client }, onOffline = { nudges++ })

        // A connection brings the question, then dies.
        val first = DaemonClient(baseUrl = daemon.url(), token = "t")
        withTimeout(10_000) { first.connect() }
        client = first
        val pumpJob = scope.pump(first, coord)
        settled()
        daemon.push(askJson("q1", "req-1"))
        val shown = withTimeout(10_000) { coord.pendingAsk.filterNotNull().first() }
        assertEquals("req-1", shown.requestId)

        first.close()
        client = null
        pumpJob.cancel()

        // Answered with no connection: kept, popup stays, the loop is nudged,
        // and nothing has reached the daemon.
        coord.answerQuestion("the fast one")
        assertEquals(setOf("req-1"), coord.unsent.value)
        assertEquals("req-1", coord.pendingAsk.value?.requestId)
        assertEquals("the loop must be nudged for a connection", 1, nudges)
        assertTrue("the answer must not have gone anywhere yet",
            daemon.received.none { it.contains("the fast one") })

        // The next connection delivers it under the request's id, and the
        // popup closes.
        val second = DaemonClient(baseUrl = daemon.url(), token = "t")
        withTimeout(10_000) { second.connect() }
        client = second
        coord.sendAnswers(second)

        val reply = awaitReceived { it.contains("the fast one") }
        assertNotNull("the answer never reached the daemon", reply)
        assertTrue("the reply must carry the question's id: $reply", reply!!.contains("\"id\":\"q1\""))
        assertTrue("the reply must be an answer envelope: $reply", reply.contains("\"answer\""))

        withTimeout(10_000) { coord.pendingAsk.first { it == null } }
        assertTrue("the answer is still marked unsent", coord.unsent.value.isEmpty())
        second.close()
        daemon.socket?.close(1000, null)
        Unit
    }

    /** Answering while connected sends the reply and closes the popup at once. */
    @Test
    fun `an answer given while connected reaches the daemon and closes the popup`() = runBlocking {
        val scope = CoroutineScope(coroutineContext + Job())
        val c = DaemonClient(baseUrl = daemon.url(), token = "t")
        withTimeout(10_000) { c.connect() }
        var nudges = 0
        val coord = PromptCoordinator(scope, connection = { c }, onOffline = { nudges++ })
        val pumpJob = scope.pump(c, coord)
        settled()

        daemon.push(askJson("q2", "req-2"))
        val shown = withTimeout(10_000) { coord.pendingAsk.filterNotNull().first() }
        assertEquals("req-2", shown.requestId)

        coord.answerQuestion("the simple one")

        val reply = awaitReceived { it.contains("the simple one") }
        assertNotNull("the answer never reached the daemon", reply)
        assertTrue("the reply must carry the question's id: $reply", reply!!.contains("\"id\":\"q2\""))
        withTimeout(10_000) { coord.pendingAsk.first { it == null } }
        assertTrue(coord.unsent.value.isEmpty())
        assertEquals("a live connection needs no nudge", 0, nudges)
        pumpJob.cancel()
        c.close()
        daemon.socket?.close(1000, null)
        Unit
    }

    /**
     * The daemon asks again on every reconnect with the same request id. A
     * question already answered here — still unsent, or already sent — gets
     * the same answer automatically and is not shown again.
     */
    @Test
    fun `a question asked again is answered with the same answer and not shown`() = runBlocking {
        val scope = CoroutineScope(coroutineContext + Job())
        var client: DaemonClient? = null
        val coord = PromptCoordinator(scope, connection = { client }, onOffline = {})

        // The question arrives and is answered here with no connection, so the
        // answer is kept and still unsent.
        val unused = DaemonClient(baseUrl = daemon.url(), token = "t")
        coord.onAsk(unused, AskRequest(
            id = JsonPrimitive("q3"), requestId = "req-3", sessionId = "S1",
            question = "which design?", choices = emptyList(),
        ))
        assertEquals("req-3", withTimeout(10_000) { coord.pendingAsk.filterNotNull().first() }.requestId)
        coord.answerQuestion("the fast one")
        assertEquals(setOf("req-3"), coord.unsent.value)
        unused.close()

        // The reconnect delivers the stored answer, and the popup closes.
        val second = DaemonClient(baseUrl = daemon.url(), token = "t")
        withTimeout(10_000) { second.connect() }
        client = second
        val pumpJob = scope.pump(second, coord)
        settled()
        coord.sendAnswers(second)
        val reply = awaitReceived { it.contains("the fast one") && it.contains("\"id\":\"q3\"") }
        assertNotNull("the stored answer never reached the daemon", reply)
        withTimeout(10_000) { coord.pendingAsk.first { it == null } }

        // The daemon asks the same request again, under a new rpc id. It must
        // be answered with the stored one, not shown.
        daemon.push(askJson("q9", "req-3"))
        val reasked = awaitReceived { it.contains("the fast one") && it.contains("\"id\":\"q9\"") }
        assertNotNull("the re-asked question was not answered automatically", reasked)
        settled()
        assertNull("the re-ask must not show the popup again", coord.pendingAsk.value)

        // And asked a third time after that, the same: the answer is remembered.
        daemon.push(askJson("q10", "req-3"))
        val again = awaitReceived { it.contains("the fast one") && it.contains("\"id\":\"q10\"") }
        assertNotNull("a later re-ask was not answered automatically", again)
        settled()
        assertNull(coord.pendingAsk.value)

        pumpJob.cancel()
        second.close()
        daemon.socket?.close(1000, null)
        Unit
    }
}