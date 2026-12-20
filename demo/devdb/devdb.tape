# Three agents share one dev database: first without a lock, then through dibs.
# Render from the repo root:
#   vhs demo/devdb/devdb.tape   (needs vhs, tmux, go, sqlite3; needs a bucket from `dibs init` and AWS credentials)
Output demo/devdb/devdb.gif

Set Shell "bash"
Set FontSize 15
Set Width 1400
Set Height 820
Set Padding 20
Set Theme "Catppuccin Mocha"
Set WindowBar Colorful
Set BorderRadius 10
Set Framerate 20

Hide
Type "export PATH=$PATH:$HOME/go/bin"
Enter
Type "clear; bash demo/devdb/stage.sh"
Enter
Sleep 2s
Show
Sleep 2s

# Act 1: no lock. Start the agents without showing the tmux command.
Hide
Ctrl+B
Type ":wait-for -S go1"
Enter
Show
Sleep 7s

# Act 2: the fix. Change the caption, pause so it can be read, then start the agents again.
Hide
Ctrl+B
Type ":set status-left ' act 2: the same agents, each test run wrapped in: dibs run locks/devdb -- ./test.sh '"
Enter
Show
Sleep 2500ms
Hide
Ctrl+B
Type ":wait-for -S go2"
Enter
Show
Sleep 14s
