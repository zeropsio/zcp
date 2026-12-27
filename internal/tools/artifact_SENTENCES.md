# Publishing at a public link (`artifact.go`)

- AR-UPLOAD — If zcp loses the reply or the link, the agent learns whether HQ confirmed the upload. It asks the person to check Public links and avoids repeating the upload. Breaks: the agent publishes a second link or overwrites a newer update.
- AR-MAKER — Only the Mate that first published the link gets instructions to update or withdraw it by ID. Breaks: a Mate promises to end a public link that it cannot withdraw.
- AR-MISSING — If HQ finds no link for this Mate by ID, the agent learns that the link may still open. Breaks: the agent guesses who published it or assumes it expired.
- AR-WORDS — The agent is told why nothing was published and what to do next: the artifact service's own words on a file it does not take, to withdraw a link when the application has the most allowed, and, where public links are not available, to publish it nowhere else. Breaks: the agent retries what cannot work, or puts the person's page on some other public host.
- AR-NEXT — The result of showing a page names zerops_artifact and the page's file for a public link, and says to use no other host, only where that tool is there. Breaks: an agent with a host of its own puts the page there, where nobody on the team can see it or turn it off.
