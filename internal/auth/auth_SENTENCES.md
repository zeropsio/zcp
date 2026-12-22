# Auth

- AU-KEY — zcp's key comes from ZCP_API_KEY alone: without it a start fails naming the variable, whatever login zcli has on the machine. Breaks: zcp acts with the login a person gave to another program, in whatever project that login last selected.
- AU-RETRY — A start-up read Zerops answers transiently (the network, a timeout, the rate limit, its own 5xx) is asked again once after the wait, with one stderr line; a refusal is not asked again, nor is a caller whose time ends before the wait, who is told at once with no line, and a second transient answer fails naming the retry. Breaks: one transient Zerops answer at a serve's start takes the zerops_* tools from its agent's whole conversation.
