# lazybus — glossary

**Peek**:
Reading messages from an entity or its dead-letter queue without locking them and without changing their delivery count.
_Avoid_: browse-lock, receive (receive implies a lock or removal)

**Dead-letter Markers**:
The application properties `DeadLetterReason` and `DeadLetterErrorDescription` that Service Bus attaches when it dead-letters a message. A repaired message never carries them.

**Property Edit**:
A single typed change to one application property of a message: set a key (add or change) to a value of a named property type, or remove the key. Dead-letter Markers are never a Property Edit target; the repair drops them itself. A changed key keeps its existing type unless the edit names another.
_Avoid_: property override, header edit

**Pending Edits**:
The Property Edits, body edit and Subject/ContentType changes a user has prepared for one dead-letter message and not yet resubmitted. They live in memory only.

**Resubmit Target**:
The sendable entity — a queue or topic on the same namespace — that receives the repaired copy. Defaults to the dead-letter message's source entity.
_Avoid_: destination, forward-to (collides with the ForwardTo entity property)

**DLQ Repair**:
Taking one dead-letter message, optionally applying its Pending Edits, sending the result to the Resubmit Target and removing the original from the dead-letter queue, with the Dead-letter Markers stripped from the copy. A repair with zero edits is still a DLQ Repair. Sending a copy while the original stays dead-lettered is not.
_Avoid_: resend, replay, requeue (other tools use these for the copy-and-leave flow)
"Resubmit" is the user-facing verb for a DLQ Repair (the `r` key, the Resubmitted outcome).

**Bulk Resubmit**:
Any number of picked dead-letter messages of one entity repaired after one confirmation, in calls of at most 50: one scan per call finds its messages, then each gets its own DLQ Repair in turn, stopping at the first Send Uncertain or Resubmit Cleanup Pending.
_Avoid_: batch repair, mass resubmit (code uses "batch" for the call's types)

**DLQ Delete**:
Permanently removing picked or selected dead-letter messages without sending anything, after writing a backup file of the original messages.
_Avoid_: purge, cleanup

**Finish Cleanup**:
Checking the dead-letter queue for the original of a Resubmit Cleanup Pending message and removing it if present. Finish Cleanup sends nothing.
_Avoid_: delete, purge (DLQ Delete is another action)

**Resubmit Cleanup Pending**:
The outcome of a DLQ Repair where the Resubmit Target acknowledged the send and completion of the original remains unconfirmed. The original may already have left the dead-letter queue.
_Avoid_: partial resubmit, warning

**Send Uncertain**:
The outcome of a DLQ Repair where the send to the Resubmit Target ended ambiguously (timeout, dropped link): acceptance is unknown and the original was not completed by this repair. Another resubmit requires an operator decision.

**Context Stack**:
The ordered set of UI contexts (side panels, main pane, popups, menus, filter) where only the top context receives keys and `esc` pops one level.

## Relationships

- A DLQ Repair, Bulk Resubmit, Finish Cleanup or DLQ Delete holds locks only for its own call; nothing else in lazybus ever holds a lock.
- Pending Edits belong to exactly one dead-letter message; a DLQ Repair consumes them.
- A Resubmit Cleanup Pending message is resolved by a Finish Cleanup, never by a second DLQ Repair.
