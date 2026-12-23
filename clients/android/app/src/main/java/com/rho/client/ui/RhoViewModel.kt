package com.rho.client.ui

import android.app.Application
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import com.rho.client.data.MirrorDb
import com.rho.client.data.OutboxWorker
import com.rho.client.data.SessionRepository
import com.rho.client.data.SessionRow
import com.rho.client.net.DaemonClient
import com.rho.client.net.DaemonException
import com.rho.client.net.Incoming
import com.rho.client.net.SessionSummary
import com.rho.client.protocol.EventType
import com.rho.client.protocol.RhoJson
import com.rho.client.settings.Settings
import com.rho.client.settings.SettingsStore
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.conflate
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.launch
import kotlinx.serialization.builtins.ListSerializer
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.put

/** A session as the list shows it: the mirror's row plus what was last asked. */
data class SessionCard(
    val row: SessionRow,
    val prompt: String,
    /** Its parent and labels: what places it in a run. */
    val options: com.rho.client.protocol.Options = com.rho.client.protocol.Options(),
) {
    /**
     * What names it in a list: the last thing asked, or for a run's home,
     * which is never asked anything, the first line of its brief.
     */
    val title: String
        // A goal's runs have briefs that open "# Title"; the title is the words.
        get() = prompt.ifBlank { options.description.lineSequence().map { it.trim() }.firstOrNull { it.isNotEmpty() }.orEmpty().trimStart('#') }
            // One line of words: a step's prompt opens "Do task 2 of 4:" and a
            // blank line, which left the card saying nothing but that.
            .replace(Regex("\\s+"), " ").trim()
}

class RhoViewModel(app: Application) : AndroidViewModel(app) {

    private val db = MirrorDb.get(app)

    private val repo = SessionRepository(db)
    private val settingsStore = SettingsStore(app)

    private var client: DaemonClient? = null

    private val _connection = MutableStateFlow(Connection.Offline)
    val connection: StateFlow<Connection> = _connection.asStateFlow()

    /** The sessions opened in the list to show what is under them. Kept for the app's life, not saved (issue 135). */
    private val _expanded = MutableStateFlow<Set<String>>(emptySet())
    val expanded: StateFlow<Set<String>> = _expanded.asStateFlow()

    fun toggleExpanded(id: String) {
        _expanded.value = if (id in _expanded.value) _expanded.value - id else _expanded.value + id
    }

    private val _error = MutableStateFlow<String?>(null)
    val error: StateFlow<String?> = _error.asStateFlow()

    private val loop = ConnectionLoop(
        scope = viewModelScope,
        connection = _connection,
        error = _error,
        connectOnce = ::connectOnce,
        // Why a connection ended is the one thing the daemon's log cannot say:
        // it only sees the phone go away.
        log = { android.util.Log.w("rho", it) },
    )

    /**
     * Whether a compaction is in flight. It is a model call on the daemon and
     * takes minutes on a local model, during which nothing else changes on
     * screen — so without this the control looks like it did nothing.
     */
    private val _compacting = MutableStateFlow(false)
    val compacting: StateFlow<Boolean> = _compacting.asStateFlow()

    val settings: StateFlow<Settings?> =
        settingsStore.settings.stateIn(viewModelScope, SharingStarted.Eagerly, null)

    /** The screens read the mirror, never the socket. */
    val sessions: StateFlow<List<SessionCard>> =
        repo.watchSessions()
            .map { rows -> rows.map { SessionCard(it, repo.latestPrompt(it.id), repo.latestOptions(it.id)) } }
            // Every event in every session touches the sessions table, and each
            // pass parses a prompt per session: not work for the main thread.
            .flowOn(Dispatchers.Default)
            .stateIn(viewModelScope, SharingStarted.Eagerly, emptyList())

    /** The sessions being fetched right now (issue 179). */
    private val inFlight = InFlight()
    val syncing: StateFlow<Set<String>> = inFlight.ids

    /**
     * Whether a connection is still listing and fetching every session, which
     * on a phone that has been away is most of what it does at first.
     */
    private val _catchingUp = MutableStateFlow(false)
    val catchingUp: StateFlow<Boolean> = _catchingUp.asStateFlow()

    private suspend fun sync(c: DaemonClient, id: String) = inFlight.track(id) { repo.sync(c, id) }

    fun watchSession(id: String) = repo.watchSession(id)
    fun watchEvents(id: String) = repo.watchEvents(id)
    fun watchPending(id: String) = repo.watchPending(id)

    /** Folds or unfolds the task card, remembered across sessions and restarts. */
    fun setTasksCollapsed(collapsed: Boolean) {
        viewModelScope.launch { settingsStore.saveTasksCollapsed(collapsed) }
    }

    private val feeds = HashMap<String, StateFlow<TranscriptView>>()

    /**
     * One session's transcript, projected off the main thread and one new row
     * at a time (issue 82).
     *
     * The same flow comes back for the same session. A screen that asked for a
     * fresh one on every recomposition restarted the query each time, and every
     * event in any session recomposes it.
     */
    fun transcript(sessionId: String): StateFlow<TranscriptView> = feeds.getOrPut(sessionId) {
        val feed = TranscriptFeed()
        repo.watchLastOrdinal(sessionId)
            .distinctUntilChanged()
            // Ten new rows or one: either way the next read takes all of them.
            .conflate()
            .map { newest ->
                // A mirror emptied underneath starts its ordinals again.
                if ((newest ?: 0L) < feed.lastOrdinal) feed.reset()
                feed.add(repo.rowsAfter(sessionId, feed.lastOrdinal))
                feed.view()
            }
            .flowOn(Dispatchers.Default)
            .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), TranscriptView())
    }

    /**
     * Brings one session up to date now, ahead of the rest.
     *
     * A connection catches up on every session in turn, and the one being read
     * would otherwise wait its place in that queue, showing "Not downloaded"
     * the whole time.
     */
    fun syncNow(sessionId: String) {
        val c = client ?: return
        viewModelScope.launch { runCatching { sync(c, sessionId) } }
    }

    /** Appearance saves without disturbing the connection. */
    fun setAppearance(scheme: com.rho.client.ui.theme.Scheme, mode: com.rho.client.ui.theme.Mode) {
        viewModelScope.launch { settingsStore.saveAppearance(scheme, mode) }
    }

    fun save(settings: Settings) {
        viewModelScope.launch {
            settingsStore.save(settings)
            reconnect()
        }
    }

    /**
     * Makes sure a connection is being kept up. Safe to call as often as the
     * screen likes: one already running is left alone.
     */
    fun connect() = loop.start()

    /** Drops the connection and starts again, for new settings. */
    fun reconnect() = loop.start(restart = true)

    /**
     * Called when the app comes to the foreground.
     *
     * Android freezes a backgrounded process, which kills the socket without the
     * loop ever noticing. Coming back is the moment to try again, rather than
     * waiting out a backoff that elapsed while frozen.
     */
    fun onForeground() = loop.nudge()

    /** One connection, for as long as it lasts. Returns only when there is nowhere to connect. */
    private suspend fun connectOnce(onConnected: () -> Unit) {
        val s = settings.first { it != null }!!
        if (s.host.isBlank()) return
        val c = DaemonClient(baseUrl = "http://${s.host}:${s.port}/", token = s.token)
        try {
            c.connect()
            client = c
            onConnected()
            // An answer given while offline goes before anything else.
            sendAnswers(c)
            runConnected(c)
        } finally {
            // A newer connection's catch-up is its own to end.
            if (client === c) _catchingUp.value = false
            // The socket outlives the coroutine unless it is closed here.
            // Cancelling stops the collection, not the connection, and a
            // reconnect that only dropped the reference left the old websocket
            // open: the daemon has logged five live ones from this phone at
            // once, all reaped together when the OS froze the process.
            runCatching { c.close() }
            // Only if it is still ours. A newer loop may already have connected
            // and installed its own, and clearing that would say offline over a
            // live connection and fail the next prompt.
            if (client === c) client = null
        }
    }

    private suspend fun runConnected(c: DaemonClient): Nothing = coroutineScope {
        // Pushes are drained from the start. Catching up subscribes to every
        // session in turn, and each starts pushing at once: left undrained
        // until the catch-up ended, they filled the client's buffer, and a
        // full buffer is a lost event or a permission prompt never shown.
        val pump = launch { pump(c) }

        _catchingUp.value = true
        val listed = c.callOrThrow("rho.session.list").jsonObject["sessions"]
            ?.jsonArray
            ?.map { RhoJson.decodeFromJsonElement(SessionSummary.serializer(), it) }
            ?: emptyList()
        repo.forgetUnlisted(listed)
        repo.recordSessions(listed)

        // Anything composed offline goes as soon as there is a connection.
        repo.flushOutbox(c)

        // Every connect registers, so a rotated token or a reinstalled app
        // reaches the daemon without anything remembering to.
        launch { registerForPushes(c) }

        for (summary in listed) {
            runCatching { sync(c, summary.sessionId) }
        }
        _catchingUp.value = false

        // Sessions made after this point are only heard of by asking again: a
        // run makes one for every step, and they should appear as it works.
        val refresher = launch {
            while (true) {
                delay(SESSION_REFRESH_MS)
                runCatching { repo.refreshSessions(c) }.onSuccess { fresh ->
                    for (id in fresh) runCatching { sync(c, id) }
                }
            }
        }

        // incoming never completes, so the drop is what this waits on.
        val reason = c.awaitClosed()
        pump.cancel()
        refresher.cancel()
        throw DaemonException(reason)
    }

    /** Acts on what the daemon pushes, for as long as the connection lasts. */
    private suspend fun pump(c: DaemonClient) {
        c.incoming.collect { msg ->
            when (msg) {
                is Incoming.Event -> {
                    repo.record(msg)
                    // The snapshot is authoritative; taps stop speaking.
                    if (msg.value.event.type == EventType.TASKS) {
                        _tapped.value = _tapped.value - msg.value.sessionId
                    }
                }
                is Incoming.Permission -> {
                    // Asked again after an answer that never arrived: give the
                    // same answer instead of asking the person twice.
                    val given = promptAnswers.answerFor(msg.value.requestId, msg.value.id)
                    if (given == null) {
                        _pendingPermission.value = msg.value
                    } else {
                        runCatching { c.respond(given.rpcId, given.reply) }
                            .onSuccess { promptAnswers.sent(given.requestId) }
                    }
                }
                is Incoming.Ask -> {
                    // Asked again after an answer that never arrived: give the
                    // same answer instead of asking the person twice.
                    val given = promptAnswers.answerFor(msg.value.requestId, msg.value.id)
                    if (given == null) {
                        _asks.value = withQuestion(_asks.value, msg.value)
                    } else {
                        runCatching { c.respond(given.rpcId, given.reply) }
                            .onSuccess { promptAnswers.sent(given.requestId) }
                    }
                }
                else -> Unit
            }
        }
    }

    private val _pendingPermission = MutableStateFlow<com.rho.client.net.PermissionRequest?>(null)
    val pendingPermission: StateFlow<com.rho.client.net.PermissionRequest?> =
        _pendingPermission.asStateFlow()

    private val promptAnswers = PromptAnswers()

    /** Prompts answered here that no connection has taken yet. */
    val unsentPromptAnswers: StateFlow<Set<String>> = promptAnswers.unsent

    /**
     * Answers the prompt on screen. With no connection the answer is kept and
     * goes on the next one, and the prompt stays up saying so until then:
     * dropping it silently is what made holding to approve look broken.
     */
    fun answerPermission(approve: Boolean) {
        val req = _pendingPermission.value ?: return
        promptAnswers.record(req.requestId, req.id, permissionReply(approve))
        val c = client
        if (c == null) {
            loop.nudge()
            return
        }
        viewModelScope.launch { sendAnswers(c) }
    }

    /** Hands every unsent answer to [c], closing each prompt it takes. */
    private suspend fun sendAnswers(c: DaemonClient) {
        for (a in promptAnswers.pending()) {
            runCatching { c.respond(a.rpcId, a.reply) }.onSuccess {
                promptAnswers.sent(a.requestId)
                if (_pendingPermission.value?.requestId == a.requestId) _pendingPermission.value = null
                _asks.value = _asks.value.filterNot { it.requestId == a.requestId }
            }
        }
    }

    /**
     * The questions agents are waiting on, oldest first. Each session asks one
     * at a time, but several sessions can be waiting at once.
     */
    private val _asks = MutableStateFlow<List<com.rho.client.net.AskRequest>>(emptyList())

    /** The question on screen: the oldest one waiting. */
    val pendingAsk: StateFlow<com.rho.client.net.AskRequest?> = _asks
        .map { it.firstOrNull() }
        .stateIn(viewModelScope, SharingStarted.Eagerly, null)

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
        val c = client
        if (c == null) {
            loop.nudge()
            return
        }
        viewModelScope.launch { sendAnswers(c) }
    }

    /**
     * Tasks tapped but not yet confirmed by a snapshot, so a tap shows at once
     * rather than two seconds later.
     */
    private val _tapped = MutableStateFlow<Map<String, Set<String>>>(emptyMap())
    val tapped: StateFlow<Map<String, Set<String>>> = _tapped.asStateFlow()

    /** Completes a task. `update_tasks` takes the whole snapshot, not a diff. */
    fun completeTask(sessionId: String, tasks: List<com.rho.client.protocol.Task>, taskId: String) {
        _tapped.value = _tapped.value + (sessionId to (_tapped.value[sessionId].orEmpty() + taskId))
        viewModelScope.launch {
            val c = client
            if (c == null) {
                forget(sessionId, taskId)
                _error.value = "not connected"
                return@launch
            }
            try {
                c.callOrThrow("rho.session.update_tasks", buildJsonObject {
                    put("session_id", sessionId)
                    put(
                        "tasks",
                        RhoJson.encodeToJsonElement(
                            ListSerializer(com.rho.client.protocol.Task.serializer()),
                            withDone(tasks, taskId),
                        ),
                    )
                })
            } catch (e: Exception) {
                forget(sessionId, taskId)
                _error.value = e.message
            }
        }
    }

    private fun forget(sessionId: String, taskId: String) {
        _tapped.value = _tapped.value + (sessionId to (_tapped.value[sessionId].orEmpty() - taskId))
    }

    /** Queues a prompt, written locally first so losing signal cannot lose it. */
    // ------------------------------------------------------------- browsing

    private val _browse = MutableStateFlow(BrowseState())
    val browse: StateFlow<BrowseState> = _browse.asStateFlow()

    /**
     * Opens one level of the daemon's directory tree.
     *
     * A null path asks for the configured roots, which is how the picker
     * starts. A failure is shown in place rather than closing the screen: the
     * reader is one tap from somewhere that works.
     */
    fun openDirectory(path: String?) {
        val c = client
        if (c == null) {
            _browse.value = _browse.value.copy(error = "not connected", loading = false)
            return
        }
        _browse.value = _browse.value.copy(loading = true, error = null)
        viewModelScope.launch {
            try {
                _browse.value = _browse.value.applied(repo.browse(c, path))
            } catch (e: Exception) {
                _browse.value = _browse.value.copy(
                    loading = false,
                    error = e.message ?: "could not read that directory",
                )
            }
        }
    }

    /** Resets the picker to the roots, so reopening it does not resume mid-tree. */
    fun startBrowsing(purpose: Purpose = Purpose.Session) {
        _browse.value = BrowseState(purpose = purpose)
        openDirectory(null)
    }

    /**
     * Creates a directory where the picker currently is, and moves into it.
     *
     * Moving in is the point: a directory made and then left behind is a step
     * for nothing, and "Start here" is the next tap.
     */
    fun createDirectory(name: String) {
        val c = client
        val at = _browse.value.at
        if (c == null || at.isEmpty()) {
            _browse.value = _browse.value.copy(error = "not connected")
            return
        }
        _browse.value = _browse.value.copy(loading = true, error = null)
        viewModelScope.launch {
            try {
                _browse.value = _browse.value.applied(repo.createDirectory(c, at, name))
            } catch (e: Exception) {
                _browse.value = _browse.value.copy(
                    loading = false,
                    error = e.message ?: "could not create that directory",
                )
            }
        }
    }

    /**
     * Starts a session in [workspace] and hands its id to [onCreated].
     *
     * The caller navigates rather than this doing it, so the view model does
     * not have to know what a screen is.
     */
    fun createSession(workspace: String, onCreated: (String) -> Unit) {
        val c = client
        if (c == null) {
            _browse.value = _browse.value.copy(error = "not connected")
            return
        }
        _browse.value = _browse.value.copy(loading = true, error = null)
        viewModelScope.launch {
            try {
                val id = repo.createSession(c, workspace)
                _browse.value = _browse.value.copy(loading = false)
                if (id.isNotEmpty()) onCreated(id)
            } catch (e: Exception) {
                _browse.value = _browse.value.copy(
                    loading = false,
                    error = e.message ?: "could not start a session there",
                )
            }
        }
    }

    fun sendPrompt(sessionId: String, text: String) {
        viewModelScope.launch {
            repo.queuePrompt(sessionId, text, newClientId())
            val c = client
            if (c == null) {
                repo.noteOutboxError("not connected")
            } else {
                runCatching { repo.flushOutbox(c) }
                    .onFailure { repo.noteOutboxError(it.message ?: "send failed") }
            }
            // Whatever happened just now, the queue is drained again when
            // there is a network, with or without this app in the foreground.
            if (repo.pendingCount() > 0) OutboxWorker.schedule(getApplication())
        }
    }

    /** Prompts the daemon refused for good, app-wide. */
    fun watchBlocked() = repo.watchBlocked()

    /**
     * Puts a blocked prompt back in the queue and tries it straight away.
     * Worth doing after resuming the session it was meant for.
     */
    fun retryBlocked(clientId: String) {
        viewModelScope.launch {
            repo.retryBlocked(clientId)
            client?.let { runCatching { repo.flushOutbox(it) } }
            if (repo.pendingCount() > 0) OutboxWorker.schedule(getApplication())
        }
    }

    fun discardBlocked(clientId: String) {
        viewModelScope.launch { repo.discardBlocked(clientId) }
    }

    /**
     * Resumes a paused session. Spec 7.9 takes only `paused`; a completed or
     * errored session is terminal and the caller is offered a new session
     * instead, so a refusal here is worth surfacing rather than swallowing.
     */
    /**
     * Stops the turn in flight. The daemon records the partial reply as
     * interrupted and returns the session to idle, so nothing said so far is
     * lost.
     */
    fun interruptSession(sessionId: String) {
        viewModelScope.launch {
            val c = client
            if (c == null) {
                _error.value = "not connected"
                return@launch
            }
            runCatching { repo.interruptSession(c, sessionId) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = it.message }
        }
    }

    fun resumeSession(sessionId: String) {
        viewModelScope.launch {
            val c = client
            if (c == null) {
                _error.value = "not connected"
                return@launch
            }
            runCatching { repo.resumeSession(c, sessionId) }
                .onSuccess {
                    _error.value = null
                    // Anything queued for it was blocked on it being paused.
                    runCatching { repo.flushOutbox(c) }
                }
                .onFailure { _error.value = it.message ?: "could not resume the session" }
        }
    }

    /**
     * Summarises the session's history on request (spec 7.15).
     *
     * A success needs no message of its own: the daemon appends a `compaction`
     * event and the transcript renders it. A refusal does — the daemon turns
     * one down while it is running, and the reason is the whole point.
     */
    fun compactSession(sessionId: String) {
        if (_compacting.value) return
        viewModelScope.launch {
            val c = client
            if (c == null) {
                _error.value = "not connected"
                return@launch
            }
            _compacting.value = true
            runCatching { repo.compactSession(c, sessionId) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = compactFailure(it) }
            _compacting.value = false
        }
    }

    /** Sets a session's context size; a refusal shows in the banner. */
    fun setContext(sessionId: String, size: String) {
        viewModelScope.launch {
            val c = client
            if (c == null) {
                _error.value = "not connected"
                return@launch
            }
            runCatching { repo.setContext(c, sessionId, size) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = "context not changed: ${it.message}" }
        }
    }

    /** Sets a session's effort, "" for the server's; a refusal shows in the banner. */
    fun setEffort(sessionId: String, level: String) {
        viewModelScope.launch {
            val c = client
            if (c == null) {
                _error.value = "not connected"
                return@launch
            }
            runCatching { repo.setEffort(c, sessionId, level) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = "effort not changed: ${it.message}" }
        }
    }

    // ------------------------------------------------------------- archive

    private val _archived = MutableStateFlow<List<SessionSummary>?>(null)

    /** The daemon's archive, or null until it has been asked for. */
    val archived: StateFlow<List<SessionSummary>?> = _archived.asStateFlow()

    /**
     * Starts a run in [workspace] from the list: a home session made with the
     * brief as its description and labeled for the runner in the same call, so
     * the runner never finds a requested run without its brief. Its id goes to
     * [onCreated], and a failure's reason to [onFailed].
     */
    fun createRun(workspace: String, brief: String, onCreated: (String) -> Unit, onFailed: (String) -> Unit, goal: Boolean = false) {
        viewModelScope.launch {
            val c = client ?: run { onFailed("not connected: a run is started on the daemon"); return@launch }
            // A goal is made the same way, with the goal's label: the runner
            // breaks it into runs (docs/specs/2026-10-06-goals-design.md).
            val labels = if (goal) goalLabels(emptyList()) else runLabels(emptyList())
            runCatching { repo.createSession(c, workspace, description = brief.trim(), labels = labels) }
                .onSuccess { id -> if (id.isNotEmpty()) onCreated(id) else onFailed("the daemon made no session") }
                .onFailure { onFailed(it.message ?: "could not start the run") }
        }
    }

    /**
     * Hands a session to the runner with an optional brief. It needs the
     * daemon: a run started offline would be a label nobody set.
     */
    fun startRun(sessionId: String, brief: String, labels: List<String>) {
        viewModelScope.launch {
            val c = client ?: run { _error.value = "not connected: a run is started on the daemon"; return@launch }
            runCatching { repo.startRun(c, sessionId, brief, runLabels(labels)) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = it.message ?: "could not start the run" }
        }
    }

    /**
     * Hands a session to the runner as a goal, or resumes the blocked goal it
     * is. A goal needs its text; a session that is no goal yet gets none.
     */
    fun startGoal(sessionId: String, text: String, labels: List<String>) {
        viewModelScope.launch {
            if (text.isBlank() && goalStatus(labels) == null) {
                _error.value = "a goal needs its text: /goal <what to get done>"
                return@launch
            }
            val c = client ?: run { _error.value = "not connected: a goal is started on the daemon"; return@launch }
            runCatching { repo.startGoal(c, sessionId, text, goalLabels(labels)) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = it.message ?: "could not start the goal" }
        }
    }

    /**
     * Asks the runner to pass the Claude check a run or goal is at without
     * asking Claude, by labeling its home
     * (docs/specs/2026-10-13-claude-park-and-skip-design.md).
     */
    fun skipCheck(sessionId: String, labels: List<String>) {
        viewModelScope.launch {
            val next = skipLabels(labels) ?: run { _error.value = "not at a Claude check that can be skipped"; return@launch }
            val c = client ?: run { _error.value = "not connected: a skip is asked of the daemon"; return@launch }
            runCatching { repo.setLabels(c, sessionId, next) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = it.message ?: "could not ask for the skip" }
        }
    }

    /** Asks the daemon to notify this phone, when the build can be pushed to. */
    private suspend fun registerForPushes(c: DaemonClient) {
        val token = com.rho.client.notify.pushToken(getApplication()) ?: return
        runCatching {
            c.callOrThrow("rho.device.register", buildJsonObject {
                put("token", token)
                put("name", android.os.Build.MODEL)
            })
        }
    }

    /** Puts a session away (issue 56). It leaves the list here and on the daemon. */
    fun archiveSession(sessionId: String) {
        viewModelScope.launch {
            val c = client ?: run { _error.value = "not connected"; return@launch }
            runCatching { repo.archiveSession(c, sessionId) }
                .onSuccess { _error.value = null }
                .onFailure { _error.value = it.message ?: "could not archive the session" }
        }
    }

    /** Asks the daemon what is archived. */
    fun loadArchived() {
        viewModelScope.launch {
            val c = client ?: run { _error.value = "not connected"; return@launch }
            runCatching { repo.listArchived(c) }
                .onSuccess { _archived.value = it; _error.value = null }
                .onFailure { _error.value = it.message ?: "could not list the archive" }
        }
    }

    /** Brings a session back and mirrors it, then hands over its id to open. */
    fun restoreSession(sessionId: String, then: (String) -> Unit) {
        viewModelScope.launch {
            val c = client ?: run { _error.value = "not connected"; return@launch }
            runCatching {
                repo.restoreSession(c, sessionId)
                repo.recordSessions(repo.listSessions(c).filter { it.sessionId == sessionId })
                sync(c, sessionId)
            }
                .onSuccess {
                    _error.value = null
                    _archived.value = _archived.value?.filterNot { it.sessionId == sessionId }
                    then(sessionId)
                }
                .onFailure { _error.value = it.message ?: "could not restore the session" }
        }
    }

    // ------------------------------------------------------------- stats

    private val _stats = MutableStateFlow<StatsState>(StatsState())

    /** The stats screen's numbers (issue 38). */
    val stats: StateFlow<StatsState> = _stats.asStateFlow()

    /** Asks the daemon for a session's numbers, and the days around them. */
    fun loadStats(sessionId: String) {
        _stats.value = StatsState(sessionId = sessionId, loading = true)
        viewModelScope.launch {
            val c = client ?: run {
                _stats.value = StatsState(sessionId, error = "not connected")
                return@launch
            }
            runCatching { repo.stats(c, sessionId) to runCatching { repo.usage(c, 14) }.getOrDefault(emptyList()) }
                .onSuccess { (s, days) -> _stats.value = StatsState(sessionId, session = s, days = days) }
                .onFailure { _stats.value = StatsState(sessionId, error = it.message ?: "could not load the stats") }
        }
    }

    private val _trees = MutableStateFlow<Map<String, TreeLoad>>(emptyMap())

    /** Each run's or goal's tree of stats, by its home, for the status pages. */
    val trees: StateFlow<Map<String, TreeLoad>> = _trees.asStateFlow()

    /**
     * Asks for a home's tree of stats. What was shown stays up while the
     * next answer comes; a failure is kept beside it, not in its place.
     */
    fun loadTree(home: String) {
        viewModelScope.launch {
            val c = client ?: run {
                _trees.value = _trees.value + (home to (_trees.value[home] ?: TreeLoad()).copy(error = "not connected"))
                return@launch
            }
            runCatching { repo.statsTree(c, home) }
                .onSuccess { _trees.value = _trees.value + (home to TreeLoad(tree = it)) }
                .onFailure {
                    val was = _trees.value[home] ?: TreeLoad()
                    _trees.value = _trees.value + (home to was.copy(error = it.message ?: "could not load the stats"))
                }
        }
    }

    private val _overall = MutableStateFlow(OverallStatsState())

    /** The stats screen across sessions (spec 7.25). */
    val overall: StateFlow<OverallStatsState> = _overall.asStateFlow()

    /**
     * Asks the daemon for the work across sessions over [days] of [kind]. The
     * numbers already shown stay up while the new ones load, so changing the
     * period does not blank the screen.
     */
    fun loadOverallStats(days: Int = _overall.value.days, kind: String = _overall.value.kind) {
        _overall.value = _overall.value.copy(days = days, kind = kind, loading = true, error = null)
        viewModelScope.launch {
            val c = client ?: run {
                _overall.value = OverallStatsState(days, kind, error = "not connected")
                return@launch
            }
            runCatching { repo.windowStats(c, days, kind) }
                .onSuccess { w ->
                    // A slower answer to an earlier choice must not overwrite a newer one.
                    if (_overall.value.days == days && _overall.value.kind == kind) {
                        _overall.value = OverallStatsState(days, kind, window = w)
                    }
                }
                .onFailure { _overall.value = OverallStatsState(days, kind, error = it.message ?: "could not load the stats") }
        }
    }

    private val _toolCalls = MutableStateFlow(ToolCallsState())

    /** One tool's calls, the drill-down from either stats screen (spec 7.26). */
    val toolCalls: StateFlow<ToolCallsState> = _toolCalls.asStateFlow()

    /**
     * Asks for [tool]'s calls: one session's when [sessionId] is set, else
     * across the sessions the overall screen is showing.
     */
    fun loadToolCalls(tool: String, sessionId: String?) {
        val days = _overall.value.days
        val kind = _overall.value.kind
        val asked = ToolCallsState(tool, sessionId, days, kind, loading = true)
        _toolCalls.value = asked
        viewModelScope.launch {
            val c = client ?: run {
                _toolCalls.value = asked.copy(loading = false, error = "not connected")
                return@launch
            }
            runCatching { repo.toolCalls(c, tool, days, kind, sessionId) }
                .onSuccess { got ->
                    if (_toolCalls.value == asked) {
                        _toolCalls.value = asked.copy(loading = false, calls = got.calls, truncated = got.truncated)
                    }
                }
                .onFailure { _toolCalls.value = asked.copy(loading = false, error = it.message ?: "could not load the calls") }
        }
    }

    /** The id that makes a retry safe to repeat. */
    private fun newClientId(): String =
        "outbox-" + java.util.UUID.randomUUID().toString().replace("-", "").take(20)

    override fun onCleared() {
        loop.stop()
        client?.close()
        // Not db.close(): the mirror is one instance for the whole process,
        // shared with the outbox worker. Closing it here, when the activity
        // went away with back, left the next activity in the same process a
        // closed database, and it reconnected, offline, forever.
        super.onCleared()
    }
}

/**
 * What to say when a requested compaction did not come back.
 *
 * A refusal from the daemon carries a code and its own reason, which is passed
 * through. No code means the connection went, and the daemon does not stop
 * because the phone did: the summary lands in the transcript regardless, so
 * saying it failed would be wrong.
 */
internal fun compactFailure(e: Throwable): String =
    if (e is com.rho.client.net.DaemonException && e.code == null)
        "lost the connection while summarising — the daemon carries on, and the summary will appear here when it is written"
    else e.message ?: "could not compact the session"

/** How often the session list is asked for again while connected. */
private const val SESSION_REFRESH_MS = 15_000L
