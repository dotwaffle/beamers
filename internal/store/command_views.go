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
