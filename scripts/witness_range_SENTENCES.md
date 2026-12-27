# Witness range

- WG-PUSH — A case that a push inside the checked range held and the range's last revision lacks needs a drop trailer from some commit of the range, though neither end of the range holds it. Breaks: a case added by a push whose CI never finished and removed by the next push leaves no trace at either end, and its removal lands with no decision.
- WG-OWNER — A test file the range leaves alone is held to every owner of its witnesses that the range edited, read at the range's last revision, whatever spaces or tabs stand before `witness:`. Breaks: a change removes the code a test elsewhere is proved by, and nobody hears that its witness no longer applies.
- WG-NOOWNER — A witness whose owner is missing, has a space in its path or lies outside the repository is a problem of its own, and every other witness is still judged. Breaks: one mistyped owner ends the check with a git error, and the author learns the rest only on the next run.
