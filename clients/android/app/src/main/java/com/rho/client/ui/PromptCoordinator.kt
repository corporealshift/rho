package com.rho.client.ui

import com.rho.client.net.AskRequest
import com.rho.client.net.DaemonClient
import com.rho.client.net.PermissionRequest
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch

/**
 * The prompts on screen — permission requests and questions — and the answers
 * given to them, kept until the daemon has them.
 *
 * Extracted from RhoViewModel so the whole path is testable without an
 * Application: an answer given with no connection stays pending and goes on
 * the next one, and a prompt asked again after a lost answer gets the same
 * answer automatically instead of asking the person twice (issue 207).
 *
 * [connection] is read at answer time and may be null; [onOffline] is called
 * then so the connection loop can be nudged. [scope] carries the send when
 * there is a connection.
 */
class PromptCoordinator(
    private val scope: CoroutineScope,
    private val connection: () -> DaemonClient?,
    private val onOffline: () -> Unit,
) {
    private val promptAnswers = PromptAnswers()

    /** Prompts answered here that no connection has taken yet. */
    val unsent: StateFlow<Set<String>> = promptAnswers.unsent

    private val _pendingPermission = MutableStateFlow<PermissionRequest?>(null)
    val pendingPermission: StateFlow<PermissionRequest?> = _pendingPermission.asStateFlow()

    /**
     * The questions agents are waiting on, oldest first. Each session asks one
     * at a time, but several sessions can be waiting at once.
     */
    private val _asks = MutableStateFlow<List<AskRequest>>(emptyList())

    /** The question on screen: the oldest one waiting. */
    val pendingAsk: StateFlow<AskRequest?> = _asks
        .map { it.firstOrNull() }
        .stateIn(scope, SharingStarted.Eagerly, null)

    /**
     * A permission request the daemon pushed. Asked again after an answer that
     * never arrived: give the same answer instead of asking the person twice.
     */
    suspend fun onPermission(c: DaemonClient, req: PermissionRequest) {
        val given = promptAnswers.answerFor(req.requestId, req.id)
        if (given == null) {
            _pendingPermission.value = req
        } else {
            runCatching { c.respond(given.rpcId, given.reply) }
                .onSuccess { promptAnswers.sent(given.requestId) }
        }
    }

    /** A question the daemon pushed; see [onPermission] for the re-ask case. */
    suspend fun onAsk(c: DaemonClient, req: AskRequest) {
        val given = promptAnswers.answerFor(req.requestId, req.id)
        if (given == null) {
            _asks.value = withQuestion(_asks.value, req)
        } else {
            runCatching { c.respond(given.rpcId, given.reply) }
                .onSuccess { promptAnswers.sent(given.requestId) }
        }
    }

    /**
     * Answers the prompt on screen. With no connection the answer is kept and
     * goes on the next one, and the prompt stays up saying so until then:
     * dropping it silently is what made holding to approve look broken.
     */
    fun answerPermission(approve: Boolean) {
        val req = _pendingPermission.value ?: return
        promptAnswers.record(req.requestId, req.id, permissionReply(approve))
        deliver()
    }

    /**
     * Answers the question on screen. The answer is kept until the daemon has
     * it: with no connection the popup stays up saying it is waiting, and the
     * answer goes on the next one (issue 207). A blank answer is not one, and
     * is ignored.
     */
    fun answerQuestion(answer: String) {
        val req = _asks.value.firstOrNull() ?: return
        if (!canSend(answer)) return
        promptAnswers.record(req.requestId, req.id, askReply(answer))
        deliver()
    }

    /** Hands the answer to the connection if there is one, or nudges for one. */
    private fun deliver() {
        val c = connection()
        if (c == null) {
            onOffline()
            return
        }
        scope.launch { sendAnswers(c) }
    }

    /** Hands every unsent answer to [c], closing each prompt it takes. */
    suspend fun sendAnswers(c: DaemonClient) {
        for (a in promptAnswers.pending()) {
            runCatching { c.respond(a.rpcId, a.reply) }.onSuccess {
                promptAnswers.sent(a.requestId)
                if (_pendingPermission.value?.requestId == a.requestId) _pendingPermission.value = null
                _asks.value = _asks.value.filterNot { it.requestId == a.requestId }
            }
        }
    }
}