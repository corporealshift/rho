package com.rho.client.ui

import kotlinx.serialization.json.JsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * An answer given while the phone has no live connection must still reach the
 * daemon, and a prompt asked again after a lost answer must not ask twice.
 *
 * The store carries any reply — a verdict for a permission request, text for a
 * question — so both kinds are covered here.
 */
class PromptAnswersTest {

    @Test
    fun `an answer stays unsent until a connection takes it`() {
        val a = PromptAnswers()
        a.record("r1", JsonPrimitive("r1"), permissionReply(true))
        assertEquals(setOf("r1"), a.unsent.value)
        assertEquals(listOf(permissionReply(true)), a.pending().map { it.reply })

        a.sent("r1")
        assertTrue(a.unsent.value.isEmpty())
        assertTrue(a.pending().isEmpty())
    }

    @Test
    fun `a prompt asked again gets the answer already given, under its new id`() {
        val a = PromptAnswers()
        a.record("r1", JsonPrimitive("old"), permissionReply(true))
        a.sent("r1") // went out on a socket that was already dead

        val again = a.answerFor("r1", JsonPrimitive("new"))!!
        assertEquals(permissionReply(true), again.reply)
        assertEquals(JsonPrimitive("new"), again.rpcId)
    }

    @Test
    fun `a prompt nobody answered here is shown, not answered`() {
        assertNull(PromptAnswers().answerFor("r9", JsonPrimitive("r9")))
    }

    @Test
    fun `a deny is remembered as a deny`() {
        val a = PromptAnswers()
        a.record("r1", JsonPrimitive("r1"), permissionReply(false))
        assertEquals(permissionReply(false), a.answerFor("r1", JsonPrimitive("r1"))!!.reply)
    }

    @Test
    fun `only the most recent answers are kept`() {
        val a = PromptAnswers(remember = 2)
        a.record("r1", JsonPrimitive("r1"), permissionReply(true))
        a.record("r2", JsonPrimitive("r2"), permissionReply(true))
        a.record("r3", JsonPrimitive("r3"), permissionReply(true))
        assertNull(a.answerFor("r1", JsonPrimitive("r1")))
        assertEquals(setOf("r2", "r3"), a.unsent.value)
    }

    /** Issue 207: a question's answer is text, and is kept exactly as given. */
    @Test
    fun `a question's answer is kept as the text it is`() {
        val a = PromptAnswers()
        a.record("q1", JsonPrimitive("q1"), askReply("the fast one"))
        val again = a.answerFor("q1", JsonPrimitive("q1"))!!
        assertEquals("""{"answer":"the fast one"}""", again.reply.toString())
    }
}