# dibs demo. Render with: DIBS_BUCKET=<an existing bucket> vhs demo.tape
Output demo.gif
Output demo.mp4

Set Shell "bash"
Set FontSize 20
Set Width 1280
Set Height 640
Set Padding 28
Set Theme "Catppuccin Mocha"
Set TypingSpeed 40ms
Set WindowBar Colorful
Set BorderRadius 10
Set Framerate 30

Hide
Type "export PATH=$PATH:$HOME/go/bin PS1='\[\e[1;35m\]❯\[\e[0m\] '"
Enter
Type "clear"
Enter
Sleep 500ms
Show

Type "# dibs: call dibs on anything. A global mutex on S3, no server."
Enter
Sleep 1.2s
Type "dibs list"
Enter
Sleep 1.5s

Type "# four agents race for one deploy lock..."
Enter
Sleep 800ms
Type@12ms "(for n in 1 2 3 4; do dibs run -k locks/deploy -o agent-$n --ttl 1m -- sleep 6 >/dev/null 2>&1 & done)"
Enter
Sleep 1200ms
Type "dibs watch -o ada"
Enter
Sleep 7500ms

# acquire a new lock from the dashboard (bounce + confetti)
Type "a"
Sleep 400ms
Type@70ms "ship-it"
Sleep 400ms
Enter
Sleep 2600ms

# release our own lock (it pops open)
Down
Sleep 400ms
Type "r"
Sleep 600ms
Type "y"
Sleep 2600ms

# someone else's lock: pick it
Type "r"
Sleep 600ms
Type "y"
Sleep 3s

Type "q"
Sleep 600ms
Type "dibs list"
Enter
Sleep 2s
