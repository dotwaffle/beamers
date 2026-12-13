package store

// AccessTx groups the commands that write Accounts, Credentials, and host recovery.
type AccessTx struct{ tx *CommandTx }

// Access returns the Access view of the command transaction.
func (transaction *CommandTx) Access() AccessTx { return AccessTx{tx: transaction} }

// ThemesTx groups the commands that write installation and Event theme revisions.
type ThemesTx struct{ tx *CommandTx }

// Themes returns the Themes view of the command transaction.
func (transaction *CommandTx) Themes() ThemesTx { return ThemesTx{tx: transaction} }

// PresentationTx groups the commands that write Presentation submissions.
type PresentationTx struct{ tx *CommandTx }

// Presentation returns the Presentation view of the command transaction.
func (transaction *CommandTx) Presentation() PresentationTx { return PresentationTx{tx: transaction} }

// DisplaysTx groups the commands that write Displays and Display overrides.
type DisplaysTx struct{ tx *CommandTx }

// Displays returns the Displays view of the command transaction.
func (transaction *CommandTx) Displays() DisplaysTx { return DisplaysTx{tx: transaction} }

// EventsTx groups the commands that write Events, Event Grants, and activation.
type EventsTx struct{ tx *CommandTx }

// Events returns the Events view of the command transaction.
func (transaction *CommandTx) Events() EventsTx { return EventsTx{tx: transaction} }

// VotingTx groups the commands that write Voting configuration, keys, and ballots.
type VotingTx struct{ tx *CommandTx }

// Voting returns the Voting view of the command transaction.
func (transaction *CommandTx) Voting() VotingTx { return VotingTx{tx: transaction} }

// RundownTx groups the commands that write the Rundown, its Drafts, and imports.
type RundownTx struct{ tx *CommandTx }

// Rundown returns the Rundown view of the command transaction.
func (transaction *CommandTx) Rundown() RundownTx { return RundownTx{tx: transaction} }

// SessionsTx groups the commands that move a Session through its live lifecycle.
type SessionsTx struct{ tx *CommandTx }

// Sessions returns the Sessions view of the command transaction.
func (transaction *CommandTx) Sessions() SessionsTx { return SessionsTx{tx: transaction} }

// CompetitionTx groups the commands that write Competitions, Entries, and Attachments.
type CompetitionTx struct{ tx *CommandTx }

// Competition returns the Competition view of the command transaction.
func (transaction *CommandTx) Competition() CompetitionTx { return CompetitionTx{tx: transaction} }

// ProgramTx groups the commands that write the Program channel and its items.
type ProgramTx struct{ tx *CommandTx }

// Program returns the Program view of the command transaction.
func (transaction *CommandTx) Program() ProgramTx { return ProgramTx{tx: transaction} }

// ResultsTx groups the commands that write Results, awards, and Prizegiving.
type ResultsTx struct{ tx *CommandTx }

// Results returns the Results view of the command transaction.
func (transaction *CommandTx) Results() ResultsTx { return ResultsTx{tx: transaction} }
