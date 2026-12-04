// The worker's first statement: a request made before the worker was prepared would be missed.
fetch('/ping?w=1');
