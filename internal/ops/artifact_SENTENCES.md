# What an artifact is made of (`artifact.go`)

- AF-HIDDEN — A folder is published as every file in it at its path within the folder, except its hidden files and folders (`.env`, `.git`) and its links, which are left out and named. Breaks: a secret beside the page is readable by anyone who has the link, or a page's picture is missing at its path.
- AF-INSIDE — Only what lies in the project is published: a folder or file outside it is refused, reached directly or through a linked folder. Breaks: a file of the container, such as a sign-in's credentials, is put at a public link.
- AF-COLOURS — A page made for the conversation goes to its link with every colour and font the conversation gives it, light and dark, and any other file goes as it is. Breaks: a page sent to a client opens without its colours, or a person's own file is changed on its way out.
