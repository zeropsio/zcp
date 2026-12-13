# Service stack status (unit)

- SS-WORDS — A service stack status reads as one word of the Zerops list (zerops-go ServiceStackStatusEnum), spelled as Zerops sends it, or as unknown carrying the word it got; an unknown word matches no decision and a service is live only when ACTIVE. Breaks: a word spelled apart from the list (CANCELED against CANCELLED) reads as unknown, or RUNNING, which Zerops never sends, passes as a live service.
- SS-WIRE — A service status crosses JSON as the word Zerops sent, known or not, and reads back to the same word. Breaks: an envelope, the HQ observe wire or an export carries an empty or invented status for a word zcp does not know.
