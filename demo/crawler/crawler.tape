# Three crawlers share one rate-limited site: first with no limit, then through a dibs rate limit.
# Render from the repo root:
#   vhs demo/crawler/crawler.tape   (needs vhs, tmux, go; uses DIBS_BUCKET if set, else an in-memory fake S3)
Output demo/crawler/crawler.gif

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
Type "clear; bash demo/crawler/stage.sh"
Enter
Sleep 2s
Show
Sleep 2s

# Act 1: no limit. Start the crawlers without showing the tmux command.
Hide
Ctrl+B
Type ":wait-for -S go1"
Enter
Show
Sleep 7s

# Act 2: the fix. Change the caption, pause so it can be read, then start the crawlers again.
Hide
Ctrl+B
Type ":set status-left ' act 2: the same crawlers, each waiting on a shared dibs rate limit of 2 per second '"
Enter
Show
Sleep 2500ms
Hide
Ctrl+B
Type ":wait-for -S go2"
Enter
Show
Sleep 16s
