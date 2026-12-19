# Executables a test writes (`testexec.go`)

- TX-ONEWRITER — No test file writes a file with an execute bit through os.WriteFile itself; each goes through testexec.WriteFile, which holds syscall.ForkLock while the file is open. Breaks: a parallel test forks while the stub is open for writing, the child keeps the descriptor and the stub's exec fails with "Text file busy", a red Tests run that stops the release.
