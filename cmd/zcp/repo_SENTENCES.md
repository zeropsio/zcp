# Repository read command

- RP-READ — zcp repo <repository> reads the code on HQ's main of the Mate's application in zcp's own process, writing nothing: with no path it lists main's files, a path names a file (its body, a binary one only by its size) or a folder (its files), and a path main lacks says so. Breaks: before any part exists the Mate cannot read code HQ already holds, guesses the stack and asks the person what their own repository is written in.
- RP-STOPPED — the list of repositories names the address a repository comes from only while HQ reaches it. Breaks: the agent reads from an address HQ was cut off from as if it were current.
