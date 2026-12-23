package com.rho.client.ui

import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.hasSetTextAction
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performTextInput
import com.rho.client.net.AskRequest
import com.rho.client.ui.theme.RhoTheme
import com.rho.client.ui.theme.Scheme
import kotlinx.serialization.json.JsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner

/**
 * The question popup's gestures, driven through Compose: a choice answers with
 * one tap, typed text answers with Send, and an answer waiting for a connection
 * shows that it is waiting rather than looking ignored (issue 207).
 */
@RunWith(RobolectricTestRunner::class)
class AskSheetTest {

    @get:Rule
    val compose = createComposeRule()

    private fun question(vararg choices: String) = AskRequest(
        id = JsonPrimitive(1),
        requestId = "q1",
        sessionId = "S1",
        question = "which design do you want?",
        choices = choices.toList(),
    )

    private fun show(vararg choices: String, waiting: Boolean = false): MutableList<String> {
        val answers = mutableListOf<String>()
        compose.setContent {
            RhoTheme(scheme = Scheme.Verdigris, dark = false) {
                AskSheet(question(*choices), waiting = waiting, onAnswer = { answers += it })
            }
        }
        compose.waitForIdle()
        return answers
    }

    @Test
    fun `a choice answers with one tap`() {
        val answers = show("the simple one", "the fast one")
        compose.onNodeWithText("the fast one").performClick()
        compose.waitForIdle()
        assertEquals(listOf("the fast one"), answers)
    }

    @Test
    fun `typing and sending answers with the typed text`() {
        val answers = show("the simple one")
        compose.onNode(hasSetTextAction()).performTextInput("  neither  ")
        compose.onNodeWithText("Send").performClick()
        compose.waitForIdle()
        assertEquals(listOf("neither"), answers)
    }

    @Test
    fun `send waits for something to send`() {
        show("the simple one")
        compose.onNodeWithText("Send").assertIsNotEnabled()
    }

    @Test
    fun `an answer waiting for a connection says so and takes no second answer`() {
        val answers = show("the simple one", waiting = true)
        compose.onNodeWithText(WAITING_NOTE).assertExists()
        compose.onNodeWithText("Send").assertIsNotEnabled()
        compose.onNodeWithText("the simple one").performClick()
        compose.onNodeWithText("Send").performClick()
        compose.waitForIdle()
        assertEquals(emptyList<String>(), answers)
    }

    @Test
    fun `the text field is there whether or not there are choices`() {
        show()
        compose.onNode(hasSetTextAction()).assertExists().assertIsEnabled()
    }
}