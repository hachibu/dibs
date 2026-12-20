# Four agents share two RISC-V boards, two agents per board: first flashing blind, then taking each board's lock.
# Render from the repo root:
#   vhs demo/boards/boards.tape   (needs vhs, tmux, go; uses DIBS_BUCKET if set, else an in-memory fake S3)
Output demo/boards/boards.gif

Set Shell "bash"
Set FontSize 15
Set Width 1400
Set Height 900
Set Padding 20
Set Theme "Catppuccin Mocha"
Set WindowBar Colorful
Set BorderRadius 10
Set Framerate 20

Hide
Type "export PATH=$PATH:$HOME/go/bin"
Enter
Type "clear; bash demo/boards/stage.sh"
Enter
Sleep 2s
Show
Sleep 2s

# Act 1: no limit. Start the boardss without showing the tmux command.
Hide
Ctrl+B
Type ":wait-for -S go1"
Enter
Show
Sleep 7s

# Act 2: the fix. Change the caption, pause so it can be read, then start the agents again.
Hide
Ctrl+B
Type ":set status-left ' act 2: the same agents, each board behind its own lock: dibs run -k boards/riscv-N '"
Enter
Show
Sleep 2500ms
Hide
Ctrl+B
Type ":wait-for -S go2"
Enter
Show
Sleep 16s
