# Witness range

- WG-PUSH — A case that a push inside the checked range held and the range's last revision lacks needs a drop trailer from some commit of the range, though neither end of the range holds it. Breaks: a case added by a push whose CI never finished and removed by the next push leaves no trace at either end, and its removal lands with no decision.
