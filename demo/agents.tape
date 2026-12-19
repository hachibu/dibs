# Three agents race for one staging-deploy lock. Render from the repo root:
#   DIBS_BUCKET=<an existing bucket> vhs demo/agents.tape   (needs vhs and tmux)
Output demo/agents.gif
Output demo/agents.mp4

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
Type "clear; bash demo/stage.sh"
Enter
Sleep 2s
Show
Sleep 1500ms

# Release the agents without showing the tmux command.
Hide
Ctrl+B
Type ":wait-for -S go"
Enter
Show

Sleep 3500ms
# Open the holder's live output in the dashboard.
Enter
Sleep 22s
