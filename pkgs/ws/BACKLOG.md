# ws: ideas not built yet

Kept on 14/12/2026, from a look at what other "software factories" do
(Gas Town, Beads, StrongDM's factory, OpenAI Symphony, write-ups on
running fleets of coding agents). Items 1 to 8 of that list are being
built; these are the rest, to come back to. An item leaves this file when
it is built.

9. **Trust tiers: things that may go out without Josh's `y`.** The biggest
   lever and the biggest change of policy. A written allow-list of
   unattended actions, for example: push a CI or lint fix to a branch of
   his own pull request; merge the base branch into it. Never reviews or
   comments on other people's work. Everything unattended is logged and
   listed on the Progress tab. Deliberately not in the first round: it
   changes the rule that Josh is the only writer.
10. **A cap on work in progress.** Stop starting new tasks while more
    than N items wait on Josh, and finish what is nearest done first.
    Others cap at what one person can review; ws starts whatever it is
    asked to.
11. **A lessons loop.** When a project finishes, a retrospective task
    reads its tasks' logs and reviewers' comments and proposes at most
    three changes to the instructions or skills, for Josh to accept.
12. **Priorities across projects.** One ordered list of projects that
    control and managers read, so "what next" is not decided afresh each
    time, and account limits are spent on what matters most.
13. **Search across what sessions said.** `ws grep <text>` over
    transcripts, `HANDOVER.md` and `PROJECT.md`: "what did we decide
    about X".
14. **Approve low-risk items from the phone.** Follows from the review
    brief's risk tier and from 9.
