# A deploy's pre-flight (unit)

- PC-COMMIT — A deploy of a commit is judged, and its setup and ports recorded, by the config file that commit carries, whatever the working tree holds. Breaks: an unfinished edit in the working tree refuses a commit that deploys, or a commit goes out under the working tree's setup.
