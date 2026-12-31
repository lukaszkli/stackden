FROM postgres:17-alpine
COPY serve.sh page.sh /
RUN chmod +x /serve.sh /page.sh
EXPOSE 3000
ENTRYPOINT ["/serve.sh"]
