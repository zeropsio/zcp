# Messages to the person's other Mates (`mate_messages.go`)

- MM-SERVING — Each send names the HQ message its turn serves as the Mate server's serving file holds it at that send: the id it holds as `serving.message`, an empty or absent file as `serving: {}` (a person's turn, a chain of its own), no `ZCP_SERVING_FILE` as no `serving` at all, and a file that is there but unreadable sends nothing. Breaks: a person's new instruction joins another chain's hop count and HQ refuses it as too many hops, or an unread file starts a new chain mid-conversation.
