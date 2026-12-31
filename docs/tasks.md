# Saved tasks

Ask in Telegram to “Plan a report, collect the data, then write the summary.”
Later, ask to “List my tasks” or “Continue the report from the last saved step”
in the same chat and topic. Only the creator can access a task through these tools.
In a group, replies and confirmation prompts are visible to the group.

A task stores progress across turns and restarts. It runs only during an
interactive request. Restarting the bot does not start work or replay calls.
Schedules still control timed work. No provider configuration changes are needed.

## Tool calls

1. Use `update_plan` or `task_create` with
   `{"title":"Report","steps":[{"text":"Collect"},{"text":"Write","depends_on":[1]}]}`.
   Both select the task. An identical open plan returns its existing ID.
2. Use `task_update` with `{"id":"…","revision":1,"step":1,"artifact":"data.csv"}`.
   Step numbers start at one. Dependencies must refer to earlier steps.
   An artifact is a relative path, with no file contents or access grant.
   Supply `progress` for a note or `reason` alone with ID and revision to pause.
   To extend the selected plan, give `update_plan` its ID, revision and new steps.
3. In a later turn, use `task_list` to find the task. Pass `offset` to page
   through five entries at a time or `id` for details. Call `task_resume` with
   the current ID and revision before continuing. Inspect completed steps and
   operations first. Refresh after a stale revision error.
4. Finishing the last outstanding step closes the task. Use `task_cancel` with
   ID, revision and an optional reason to close it early. Cancellation cannot
   undo dispatched work or withdraw queued uploads. Closed tasks stay closed.

## Recovery limits

While a task is selected, the bot records an intent before dispatching a
potentially mutating tool. It compares tool names and normalized JSON arguments
by digest. Attachments are compared by file bytes, even if renamed. Matching
calls in the same task are blocked. Different commands with equivalent effects,
ordinary chat replies and actions outside the selected task are outside this check.
An `executed` entry means the tool returned without an error. Check its actual
result before marking a step complete.

Wait for queued attachments to finish delivery before resuming or marking a
step complete. If the outcome is unknown after an interruption or error, check
the destination first. Only confirm the Telegram review if you can account for
the operation. Confirmation marks it `checked-skip` and never retries it.
Then ask to continue again. If unsure, cancel the review and leave the task on hold.

Each creator has up to 32 records per chat and topic under the state directory's
`tasks/` folder. At capacity the oldest closed record without pending uploads
is replaced first. Each plan allows 12 steps and 32 recorded operations.
Avoid sensitive details in titles, steps, notes, paths and file names.
